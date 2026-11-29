package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"syscall"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

// Every real-broker scenario uses distinct topics and a distinct group.
// No offset resets or destructive operations on existing topics.
func newRealWorkerFixture(t *testing.T) *rebalanceFixture {
	t.Helper()
	brokers := os.Getenv("STREAMS_REAL_KAFKA_BROKERS")
	if brokers == "" {
		t.Skip("requires isolated real Kafka broker")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
	t.Cleanup(cancel)
	sender, err := kgo.NewClient(kgo.SeedBrokers(kafkaNames(brokers)...), kgo.RecordPartitioner(kgo.ManualPartitioner()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sender.Close)
	c, err := readConfig()
	if err != nil {
		t.Fatal(err)
	}
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	c.inputHost, c.outputHost = brokers, brokers
	c.group, c.inputTopic, c.outputTopic = "worker-group-"+suffix, "worker-in-"+suffix, "worker-out-"+suffix
	c.batchSize, c.maxBatchSize, c.maxPollRecords = 1, 1, 1
	c.inactivityThreshold = 0
	c.output, c.jslt = "1000", ""
	c.rules, c.fields = []string{"id=>id"}, map[string]string{"id": "text"}
	create := kmsg.NewPtrCreateTopicsRequest()
	create.Topics = []kmsg.CreateTopicsRequestTopic{
		{Topic: c.inputTopic, NumPartitions: 2, ReplicationFactor: 1},
		{Topic: c.outputTopic, NumPartitions: 1, ReplicationFactor: 1},
	}
	created, err := create.RequestWith(ctx, sender)
	if err != nil {
		t.Fatal(err)
	}
	for _, topic := range created.Topics {
		if err := kerr.ErrorForCode(topic.ErrorCode); err != nil {
			t.Fatal(err)
		}
	}
	f := &rebalanceFixture{ctx: ctx, sender: sender, config: c}
	f.send(t, 0, "historical-0")
	f.send(t, 1, "historical-1")
	return f
}

func waitRealWorker(t *testing.T, ctx context.Context, description string, condition func() bool) {
	t.Helper()
	for ctx.Err() == nil {
		if condition() {
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(100 * time.Millisecond):
		}
	}
	t.Fatalf("timed out waiting for %s: %v", description, ctx.Err())
}

// Decode the actual broker's group assignment using the same snapshot shape
// as kfake. Stable membership, not a sleep, gates the next phase of the test.
func (f *rebalanceFixture) realMembers(t *testing.T, n int) *kfake.GroupInfo {
	t.Helper()
	var result *kfake.GroupInfo
	waitRealWorker(t, f.ctx, fmt.Sprintf("%d group members", n), func() bool {
		req := kmsg.NewPtrDescribeGroupsRequest()
		req.Groups = []string{f.config.group}
		resp, err := req.RequestWith(f.ctx, f.sender)
		if err != nil || len(resp.Groups) != 1 {
			return false
		}
		g := resp.Groups[0]
		if g.ErrorCode != 0 || g.State != "Stable" || len(g.Members) != n {
			return false
		}
		info := &kfake.GroupInfo{Group: f.config.group, State: g.State}
		for _, member := range g.Members {
			var assignment kmsg.ConsumerMemberAssignment
			if err := assignment.ReadFrom(member.MemberAssignment); err != nil {
				return false
			}
			m := kfake.GroupMember{MemberID: member.MemberID, Assignment: make(map[string][]int32)}
			for _, topic := range assignment.Topics {
				m.Assignment[topic.Topic] = topic.Partitions
			}
			info.Members = append(info.Members, m)
		}
		if info.NumAssigned() != 2 {
			return false
		}
		result = info
		return true
	})
	return result
}

func (f *rebalanceFixture) realOffsets(t *testing.T, p0, p1 int64) {
	t.Helper()
	want := [2]int64{p0, p1}
	var last [2]int64
	waitRealWorker(t, f.ctx, fmt.Sprintf("committed offsets %v (see broker group %s)", want, f.config.group), func() bool {
		req := kmsg.NewPtrOffsetFetchRequest()
		group := kmsg.NewOffsetFetchRequestGroup()
		group.Group = f.config.group
		topic := kmsg.NewOffsetFetchRequestGroupTopic()
		topic.Topic = f.config.inputTopic
		topic.Partitions = []int32{0, 1}
		group.Topics = append(group.Topics, topic)
		req.Groups = append(req.Groups, group)
		resp, err := req.RequestWith(f.ctx, f.sender)
		if err != nil || len(resp.Groups) != 1 || resp.Groups[0].ErrorCode != 0 {
			return false
		}
		last = [2]int64{-1, -1}
		for _, topic := range resp.Groups[0].Topics {
			if topic.Topic != f.config.inputTopic {
				continue
			}
			for _, p := range topic.Partitions {
				if p.ErrorCode == 0 && p.Partition >= 0 && p.Partition < 2 {
					last[p.Partition] = p.Offset
				}
			}
		}
		return last == want
	})
	t.Logf("broker committed offsets: %v", last)
}

func TestRealKafkaWorkerRebalance(t *testing.T) {
	testKafkaRebalanceDoesNotRewindOffsets(t, newRealWorkerFixture(t))
}

// The child executes the production worker loop in a distinct OS process.
// A test-only franz-go pre-commit hook makes the ack-before-commit boundary
// deterministic without adding a production worker hook.
func TestKafkaCrashWorkerChild(t *testing.T) {
	if os.Getenv("STREAMS_TEST_CRASH_CHILD") != "1" {
		t.Skip("subprocess helper")
	}
	c, err := readConfig()
	if err != nil {
		t.Fatal(err)
	}
	c.searchURL = os.Getenv("STREAMS_TEST_CRASH_SEARCH_URL")
	ctx := context.Background()
	if marker := os.Getenv("STREAMS_TEST_CRASH_COMMIT_MARKER"); marker != "" {
		ctx = kgo.PreCommitFnContext(ctx, func(*kmsg.OffsetCommitRequest) error {
			if err := os.WriteFile(marker, []byte("acknowledged"), 0600); err != nil {
				return err
			}
			// Parent sends SIGKILL while this process cannot commit.
			select {}
		})
	}
	m := newMetrics(c, time.Now())
	m.markPQReady()
	if err := runWorker(ctx, c, m); err != nil {
		t.Fatal(err)
	}
}

func (f *rebalanceFixture) crashChild(t *testing.T, searchURL, marker string) func() {
	t.Helper()
	cmd := exec.CommandContext(f.ctx, os.Args[0], "-test.run=^TestKafkaCrashWorkerChild$", "-test.v")
	cmd.Env = append(os.Environ(),
		"STREAMS_TEST_CRASH_CHILD=1", "STREAMS_TEST_CRASH_SEARCH_URL="+searchURL,
		"STREAMS_TEST_CRASH_COMMIT_MARKER="+marker,
		"KAFKA_INPUT_HOST="+f.config.inputHost, "KAFKA_OUTPUT_HOST="+f.config.outputHost,
		"KAFKA_INPUT_TOPIC="+f.config.inputTopic, "KAFKA_OUTPUT_TOPIC="+f.config.outputTopic,
		"KAFKA_GROUP_NAME="+f.config.group, "MAX_BATCH_SIZE=1", "KAFKA_MAX_POLL_RECORDS=1",
		"INACTIVITY_THRESHOLD=0", "TRANSFORM_RULES=id=>id", "MANTICORE_FIELDS=text=id",
		"OUTPUT_DOCS=1000", "JSLT_CONFIG=", "SUSPEND=0")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	killed := false
	kill := func() {
		t.Helper()
		if killed {
			return
		}
		killed = true
		if err := cmd.Process.Kill(); err != nil {
			_ = cmd.Wait()
			t.Fatalf("SIGKILL worker: %v", err)
		}
		err := cmd.Wait()
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			t.Fatalf("expected SIGKILL exit, got %v", err)
		}
		status, ok := exit.Sys().(syscall.WaitStatus)
		if !ok || !status.Signaled() || status.Signal() != syscall.SIGKILL {
			t.Fatalf("worker exit was not SIGKILL: %v", err)
		}
	}
	t.Cleanup(kill)
	return kill
}

func TestRealKafkaWorkerSIGKILL(t *testing.T) {
	for _, phase := range []string{"before-output", "after-ack-before-commit", "after-commit"} {
		t.Run(phase, func(t *testing.T) {
			f := newRealWorkerFixture(t)
			entered := make(chan struct{}, 1)
			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if phase == "before-output" {
					select {
					case entered <- struct{}{}:
					default:
					}
					select {
					case <-r.Context().Done():
					case <-release:
					}
					return
				}
				fmt.Fprint(w, `[{"data":[{"id":1,"documents":"1","tags":"{}","query":"test"}]}]`)
			}))
			t.Cleanup(server.Close)
			// Release the blocked HTTP handler even if the server has not yet
			// detected the killed client's closed connection.
			t.Cleanup(func() { close(release) })
			var marker string
			if phase == "after-ack-before-commit" {
				marker = filepath.Join(t.TempDir(), "before-commit")
			}
			kill := f.crashChild(t, server.URL, marker)
			// Verify the durable initial position before producing new input.
			f.offsets(t, 1, 1)
			f.send(t, 0, "target")
			switch phase {
			case "before-output":
				select {
				case <-entered:
				case <-f.ctx.Done():
					t.Fatal("worker did not enter PQ")
				}
				f.offsets(t, 1, 1)
			case "after-ack-before-commit":
				waitRealWorker(t, f.ctx, "acknowledged output before commit", func() bool {
					_, err := os.Stat(marker)
					return err == nil
				})
				f.offsets(t, 1, 1)
			case "after-commit":
				f.offsets(t, 2, 1)
			}
			kill()
			f.send(t, 0, "after-restart")
			// Restart with the exact same group. Let the real broker expire
			// the killed member; no administrative offset reset.
			replacement := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `[{"data":[{"id":1,"documents":"1","tags":"{}","query":"test"}]}]`)
			}))
			t.Cleanup(replacement.Close)
			killReplacement := f.crashChild(t, replacement.URL, "")
			f.offsets(t, 3, 1)
			killReplacement()
			count := 1
			if phase == "after-ack-before-commit" {
				count = 2
			}
			f.expectOutput(t, map[string]int{"target": count, "after-restart": 1})
		})
	}
}

// A small full-pipeline golden test against an actual Manticore searchd,
// with stable explicit rule IDs and no dependency on Java at runtime.
func TestRealKafkaJSLTE2E(t *testing.T) {
	if os.Getenv("STREAMS_REAL_KAFKA_BROKERS") == "" {
		t.Skip("requires isolated real Kafka broker")
	}
	searchURL := os.Getenv("STREAMS_REAL_PQ_URL")
	if searchURL == "" {
		t.Fatal("isolated Manticore PQ instance is required")
	}
	f := newRealWorkerFixture(t)
	c := f.config
	c.searchURL = searchURL
	c.rules, c.fields = []string{"title=>title"}, map[string]string{"title": "text"}
	c.output = "0011"
	c.jslt = `{"id": .id, "rules": .matching_queries, "clean": replace(.title, "<[^>]+>", "")}`
	for _, sql := range []string{
		"CREATE TABLE pq (title text) type='pq'",
		`INSERT INTO pq (id,query,tags) VALUES (101,'alpha','{"tag":"red","externalquery":"alpha-rule"}'),(102,'beta','{"tag":"blue","externalquery":"beta-rule"}')`,
	} {
		if _, err := queryAt(f.ctx, searchURL, 10*time.Second, sql); err != nil {
			t.Fatalf("prepare real PQ: %v", err)
		}
	}
	m := newMetrics(c, time.Now())
	m.markPQReady()
	ctx, cancel := context.WithCancel(f.ctx)
	done := make(chan error, 1)
	go func() { done <- runWorker(ctx, c, m) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("JSLT worker stopped: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("JSLT worker did not stop")
		}
	})
	f.offsets(t, 1, 1)
	for _, value := range []string{
		`{"id":"a","title":"<b>Alpha</b>"}`,
		`{"id":"b","title":"Beta"}`,
		`{"id":"unmatched","title":"gamma"}`,
	} {
		record := &kgo.Record{Topic: c.inputTopic, Partition: 0, Value: []byte(value)}
		if err := f.sender.ProduceSync(f.ctx, record).FirstErr(); err != nil {
			t.Fatal(err)
		}
	}
	f.offsets(t, 4, 1)
	payloads := f.expectOutput(t, map[string]int{"a": 1, "b": 1})
	want := map[string]string{
		"a": `{"id":"a","rules":[{"queryid":101,"tag":"red","query":"alpha-rule"}],"clean":"Alpha"}`,
		"b": `{"id":"b","rules":[{"queryid":102,"tag":"blue","query":"beta-rule"}],"clean":"Beta"}`,
	}
	for _, payload := range payloads {
		var got, expected map[string]any
		if err := json.Unmarshal([]byte(payload), &got); err != nil {
			t.Fatal(err)
		}
		id, ok := got["id"].(string)
		if !ok {
			t.Fatalf("missing output ID: %s", payload)
		}
		if err := json.Unmarshal([]byte(want[id]), &expected); err != nil || !reflect.DeepEqual(got, expected) {
			t.Fatalf("JSLT E2E %s: got %s, want %s", id, payload, want[id])
		}
	}
}
