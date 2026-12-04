package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

func serveWorker(ctx context.Context) error {
	start := time.Now()
	c, err := readConfig()
	if err != nil {
		return err
	}
	level := slog.LevelInfo
	switch strings.ToUpper(c.logLevel) {
	case "DEBUG", "TRACE":
		level = slog.LevelDebug
	case "WARN":
		level = slog.LevelWarn
	case "ERROR":
		level = slog.LevelError
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})))
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	m := newMetrics(c, start)
	listener, err := net.Listen("tcp", ":8081")
	if err != nil {
		return fmt.Errorf("worker health listener: %w", err)
	}
	srv := &http.Server{Handler: m.handler(), ReadHeaderTimeout: 5 * time.Second}
	defer srv.Close()
	go func() {
		if err := srv.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("health server stopped", "error", err)
			cancel(err)
		}
	}()
	slog.Info("worker HTTP listener started", "elapsed", time.Since(start))
	if os.Getenv("STREAMS_PPROF") == "1" {
		profile, err := startLocalProfiler()
		if err != nil {
			return fmt.Errorf("start local profiler: %w", err)
		}
		defer profile.Close()
	}
	if c.suspend {
		slog.Info("Worker intentionally suspended; waiting for replacement by the StatefulSet controller")
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(24 * time.Hour):
			return errors.New("suspension expired")
		}
	}
	// Kafka can join the group while the colocated searchd initializes its PQ
	// table. The first batch waits at the delivery boundary before doing work.
	go func() {
		if err := waitForPQ(ctx, c); err != nil {
			cancel(err)
			return
		}
		slog.Info("Manticore pq table ready", "elapsed", time.Since(start))
		m.markPQReady()
		go m.scaleLoop(ctx)
		m.storageLoop(ctx)
	}()
	err = runWorker(ctx, c, m)
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return err
}

// Profiling is explicitly enabled, loopback-only, and never registered on
// the public health/metrics listener. Kubernetes port-forward can reach it.
func startLocalProfiler() (*http.Server, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:6060")
	if err != nil {
		return nil, err
	}
	srv := &http.Server{Handler: localProfileHandler(), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := srv.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("local profiler stopped", "error", err)
		}
	}()
	slog.Info("Local Go profiler enabled", "address", listener.Addr().String())
	return srv, nil
}

func localProfileHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	return mux
}

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--audit-mapping" {
		if err := auditWorkerMapping(os.Stdout); err != nil {
			slog.Error("mapping configuration audit failed", "error", err)
			os.Exit(1)
		}
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := serveWorker(ctx); err != nil && ctx.Err() == nil {
		slog.Error("worker exited", "error", err)
		os.Exit(1)
	}
}
