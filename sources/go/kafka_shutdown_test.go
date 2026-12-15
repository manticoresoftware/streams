package main

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Stopping a worker while a batch is in flight must finish that batch, commit
// it, and leave nothing to replay. Records not yet started stay uncommitted.
func TestKafkaShutdownFinishesCurrentBatch(t *testing.T) {
	f := newRebalanceFixture(t, true)
	entered, release := make(chan struct{}), make(chan struct{})
	a := f.start(t, func(ctx context.Context) {
		close(entered)
		select {
		case <-release:
		case <-ctx.Done():
		}
	})
	f.members(t, 1)
	f.send(t, 0, "in-flight")
	select {
	case <-entered:
	case <-f.ctx.Done():
		t.Fatal("batch never reached PQ")
	}
	f.send(t, 1, "not-started")

	a.cancel()
	select {
	case <-a.done:
		t.Fatalf("worker abandoned its batch: %v", a.err)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	if err := a.wait(t); !errors.Is(err, context.Canceled) {
		t.Fatalf("worker exit: %v", err)
	}
	f.offsets(t, 2, 1)

	b := f.start(t, nil)
	f.offsets(t, 2, 2)
	b.stop(t)
	f.expectOutput(t, map[string]int{"in-flight": 1, "not-started": 1})
}

func TestDrainContextIsBounded(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	drain, release := drainContext(ctx, 50*time.Millisecond)
	defer release()
	cancel()
	if drain.Err() != nil {
		t.Fatal("batch was cancelled immediately on shutdown")
	}
	select {
	case <-drain.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("a stuck batch can block shutdown forever")
	}
}

// With more replicas than partitions the extra member is a ready standby, and
// takes over when the partition owners leave.
func TestKafkaWorkerWithoutPartitionsIsReady(t *testing.T) {
	f := newRebalanceFixture(t, true)
	type worker struct {
		m      *metrics
		cancel context.CancelFunc
		done   chan struct{}
	}
	var workers []worker
	for range 3 { // the input topic has two partitions
		ctx, cancel := context.WithCancel(f.ctx)
		w := worker{newMetrics(f.config, time.Now()), cancel, make(chan struct{})}
		go func() {
			defer close(w.done)
			if err := runWorker(ctx, f.config, w.m); err != nil && !errors.Is(err, context.Canceled) {
				t.Errorf("worker: %v", err)
			}
		}()
		t.Cleanup(func() { cancel(); <-w.done })
		workers = append(workers, w)
	}
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		for !ok() {
			select {
			case <-f.ctx.Done():
				t.Fatalf("timed out waiting for %s", what)
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
	f.members(t, 3)
	var idle *worker
	waitFor("two owners and one standby", func() bool {
		idle = nil
		owners := 0
		for i := range workers {
			if workers[i].m.hasAssignment.Load() {
				owners++
			} else if workers[i].m.idleMember.Load() {
				idle = &workers[i]
			}
		}
		return owners == 2 && idle != nil
	})
	if idle.m.isReady() {
		t.Fatal("standby ignored Manticore readiness")
	}
	for _, w := range workers {
		w.m.markPQReady()
		if !w.m.isReady() {
			t.Fatal("joined worker is not ready")
		}
	}
	for i := range workers {
		if &workers[i] != idle {
			workers[i].cancel()
			<-workers[i].done
		}
	}
	waitFor("standby takeover", func() bool { return idle.m.hasAssignment.Load() && !idle.m.idleMember.Load() })
}
