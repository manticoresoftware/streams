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
	if err != nil || state.lag != 7 || state.members != 2 {
		t.Fatalf("group-wide state = %+v, %v; want lag=7 members=2", state, err)
	}
}

func TestScalerOmitsInvalidGroupSnapshot(t *testing.T) {
	var received []map[string]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		row := make(map[string]string)
		for _, key := range []string{"lag", "groupLag", "groupMembers", "groupStable"} {
			row[key] = r.FormValue(key)
		}
		received = append(received, row)
		io.WriteString(w, `{"batchSize":10}`)
	}))
	defer server.Close()
	m := newMetrics(config{batchSize: 10, maxBatchSize: 100, scalerHost: strings.TrimPrefix(server.URL, "http://")}, time.Now())
	m.assigned(true)
	ctx := context.Background()
	m.lag(ctx, 0, 0, 10)
	m.updateScalerWithGroup(ctx, func(context.Context) (scalerGroupState, error) {
		return scalerGroupState{lag: 7, members: 2}, nil
	})
	m.lag(ctx, 0, 0, 10)
	m.updateScalerWithGroup(ctx, func(context.Context) (scalerGroupState, error) {
		return scalerGroupState{}, errors.New("rebalance")
	})
	if len(received) != 2 {
		t.Fatalf("got %d scaler reports", len(received))
	}
	if r := received[0]; r["lag"] != "0" || r["groupLag"] != "7" || r["groupMembers"] != "2" || r["groupStable"] != "1" {
		t.Fatalf("valid group report: %+v", r)
	}
	if r := received[1]; r["lag"] != "0" || r["groupLag"] != "" || r["groupMembers"] != "" || r["groupStable"] != "" {
		t.Fatalf("invalid group report reused stale group state: %+v", r)
	}
}
