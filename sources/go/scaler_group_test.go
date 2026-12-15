package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
)

func TestScalerGroupLagAcrossPartitions(t *testing.T) {
	f := newRebalanceFixture(t, true)
	// Join two consumers that never commit. All backlog is on one partition,
	// so an idle consumer must still report the full group lag.
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	for i := 0; i < 2; i++ {
		cl, err := kgo.NewClient(kgo.SeedBrokers(f.config.inputHost),
			kgo.ConsumeTopics(f.config.inputTopic), kgo.ConsumerGroup(f.config.group),
			kgo.Balancers(kgo.RangeBalancer()), kgo.DisableAutoCommit())
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			for ctx.Err() == nil {
				cl.PollRecords(ctx, 10)
			}
		}()
		t.Cleanup(func() {
			cancel()
			<-done
			cl.Close()
		})
	}
	f.members(t, 2)
	for i := 0; i < 7; i++ {
		f.send(t, 0, "backlog")
	}
	state, err := readScalerGroupState(f.ctx, f.sender, f.config.group, []string{f.config.inputTopic})
	if err != nil || state.lag != 7 || state.members != 2 || !state.stable {
		t.Fatalf("group-wide state = %+v, %v; want lag=7 members=2", state, err)
	}
}

func TestScalerOmitsInvalidGroupSnapshot(t *testing.T) {
	received := make(chan map[string]string, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		row := make(map[string]string)
		for _, key := range []string{"lag", "groupLag", "groupMembers", "groupStable"} {
			row[key] = r.FormValue(key)
		}
		received <- row
		io.WriteString(w, `{"batchSize":10}`)
	}))
	defer server.Close()
	m := newMetrics(config{batchSize: 10, maxBatchSize: 100, scalerHost: strings.TrimPrefix(server.URL, "http://")}, time.Now())
	m.assigned(true)
	ctx := context.Background()
	m.recordLag(m.assignmentEpoch.Load(), 0, 0)
	m.updateScalerWithGroup(ctx, func(context.Context) (scalerGroupState, error) {
		return scalerGroupState{lag: 7, members: 2, stable: true}, nil
	})
	m.recordLag(m.assignmentEpoch.Load(), 0, 0)
	m.updateScalerWithGroup(ctx, func(context.Context) (scalerGroupState, error) {
		return scalerGroupState{}, errors.New("rebalance")
	})
	m.recordLag(m.assignmentEpoch.Load(), 0, 0)
	m.updateScalerWithGroup(ctx, func(context.Context) (scalerGroupState, error) {
		return scalerGroupState{lag: 5, members: 3, stable: false}, nil
	})
	if len(received) != 3 {
		t.Fatalf("got %d scaler reports", len(received))
	}
	if r := <-received; r["lag"] != "0" || r["groupLag"] != "7" || r["groupMembers"] != "2" || r["groupStable"] != "1" {
		t.Fatalf("valid group report: %+v", r)
	}
	if r := <-received; r["lag"] != "0" || r["groupLag"] != "" || r["groupMembers"] != "" || r["groupStable"] != "" {
		t.Fatalf("invalid group report reused stale group state: %+v", r)
	}
	if r := <-received; r["groupLag"] != "5" || r["groupMembers"] != "3" || r["groupStable"] != "0" {
		t.Fatalf("rebalance must freeze batch and replica changes: %+v", r)
	}
}

func TestScalerSkipsUncommittedPartitionAndReportsUnstableGroup(t *testing.T) {
	f := newRebalanceFixture(t, true)
	// The bootstrap consumer has left. Only the input topic has commits.
	f.send(t, 1, "pending")
	if err := f.sender.ProduceSync(f.ctx, &kgo.Record{Topic: f.config.outputTopic, Value: []byte("uncommitted")}).FirstErr(); err != nil {
		t.Fatal(err)
	}
	state, err := readScalerGroupState(f.ctx, f.sender, f.config.group, []string{f.config.inputTopic, f.config.outputTopic})
	if err != nil || state.stable || state.members != 0 || state.lag != 1 {
		t.Fatalf("empty group: %+v, %v", state, err)
	}
}

func TestScalerRejectsLagAcrossAssignments(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("unexpected report for an obsolete assignment")
	}))
	defer server.Close()
	m := newMetrics(config{batchSize: 10, scalerHost: strings.TrimPrefix(server.URL, "http://")}, time.Now())
	ctx := context.Background()
	m.recordLag(m.assignmentEpoch.Load(), 0, 0)
	m.updateScaler(ctx)
	m.assigned(true)
	epoch := m.assignmentEpoch.Load()
	m.recordLag(epoch, 7, 1)
	m.updateScalerWithGroup(ctx, func(context.Context) (scalerGroupState, error) {
		m.assigned(false)
		m.assigned(true)
		return scalerGroupState{lag: 7, members: 2, stable: true}, nil
	})
	m.recordLag(epoch, 0, 1)
	m.updateScaler(ctx)
}
