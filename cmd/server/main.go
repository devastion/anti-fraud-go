// Command server runs the anti-fraud decision service.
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
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/devastion/anti-fraud-go/internal/api"
	"github.com/devastion/anti-fraud-go/internal/ingest"
	"github.com/devastion/anti-fraud-go/internal/metrics"
	"github.com/devastion/anti-fraud-go/internal/pathguard"
	"github.com/devastion/anti-fraud-go/internal/sqlitestore"
	"github.com/devastion/anti-fraud-go/internal/state"
)

const (
	defaultSnapshotPath     = "/data/sqlite-snapshot.bin"
	defaultSnapshotInterval = 5 * time.Minute
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(healthcheck())
	}
	if err := run(); err != nil {
		slog.Error("server failed", "err", err)
		os.Exit(1)
	}
}

type config struct {
	dsn, addr        string
	snapshotPath     string // "" disables snapshots
	snapshotInterval time.Duration
	testMode, pprof  bool
}

func loadConfig() (config, error) {
	c := config{
		dsn:              os.Getenv("SQLITE_PATH"),
		addr:             os.Getenv("ADDR"),
		snapshotPath:     defaultSnapshotPath,
		snapshotInterval: defaultSnapshotInterval,
		testMode:         os.Getenv("TEST_MODE") == "true",
		pprof:            os.Getenv("PPROF") == "1",
	}
	if c.dsn == "" {
		return c, errors.New("SQLITE_PATH is required")
	}
	if c.addr == "" {
		c.addr = ":8080"
	}
	if p, ok := os.LookupEnv("SNAPSHOT_PATH"); ok {
		c.snapshotPath = p
	}
	if v := os.Getenv("SNAPSHOT_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return c, fmt.Errorf("SNAPSHOT_INTERVAL %q: want a positive duration", v)
		}
		c.snapshotInterval = d
	}
	if c.snapshotPath != "" {
		if fi, err := os.Stat(filepath.Dir(c.snapshotPath)); err != nil || !fi.IsDir() {
			slog.Warn("snapshot directory is missing, snapshots disabled", "path", c.snapshotPath)
			c.snapshotPath = ""
		}
	}
	if c.snapshotPath != "" {
		for _, p := range []string{c.snapshotPath, c.snapshotPath + ".tmp"} {
			if err := pathguard.DatabaseDistinct(c.dsn, p); err != nil {
				return c, fmt.Errorf("unsafe snapshot path: %w", err)
			}
		}
	}
	return c, nil
}

func run() error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.addr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	defer listener.Close()
	return serve(ctx, cfg, listener, sqlitestore.Open)
}

func serve(ctx context.Context, cfg config, listener net.Listener, open func(context.Context, string) (*sqlitestore.Store, error)) error {
	m := &metrics.Metrics{}
	m.RegisterRejectCodes(api.RejectCodes())
	srv := &api.Server{Metrics: m, Now: time.Now, TestMode: cfg.testMode}
	mux := srv.Handler()
	if cfg.pprof {
		mux.HandleFunc("GET /debug/pprof/", pprof.Index)
		mux.HandleFunc("GET /debug/pprof/cmdline", pprof.Cmdline)
		mux.HandleFunc("GET /debug/pprof/profile", pprof.Profile)
		mux.HandleFunc("GET /debug/pprof/symbol", pprof.Symbol)
		mux.HandleFunc("GET /debug/pprof/trace", pprof.Trace)
	}
	httpSrv := &http.Server{
		Addr:              cfg.addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		// Above the 30 s default pprof CPU profile and the group-commit wait.
		WriteTimeout:   60 * time.Second,
		MaxHeaderBytes: 16 << 10,
		IdleTimeout:    120 * time.Second,
	}
	// Serve before opening SQLite, including any schema/index creation.
	errc := make(chan error, 1)
	go func() {
		slog.Info("listening", "addr", listener.Addr().String(), "testMode", cfg.testMode)
		errc <- httpSrv.Serve(listener)
	}()
	shutdownHTTP := func() {
		srv.SetReady(false)
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(shutdownCtx); err != nil {
			slog.Error("http shutdown", "err", err)
		}
	}

	db, err := open(ctx, cfg.dsn)
	if err != nil {
		shutdownHTTP()
		if ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("open sqlite: %w", err)
	}
	defer db.Close()

	type recovered struct {
		st    *state.State
		stats ingest.RecoverStats
		err   error
	}
	recc := make(chan recovered, 1)
	go func() {
		st, stats, err := ingest.Recover(ctx, db, cfg.snapshotPath, 0)
		recc <- recovered{st, stats, err}
	}()
	var rec recovered
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		slog.Info("interrupted during recovery")
		shutdownHTTP()
		return nil
	case rec = <-recc:
	}
	if ctx.Err() != nil {
		shutdownHTTP()
		return nil
	}
	if rec.err != nil {
		shutdownHTTP()
		return fmt.Errorf("recovery: %w", rec.err)
	}
	st, stats := rec.st, rec.stats
	// Drop append slack and return replay garbage to the OS before serving.
	st.Trim()
	debug.FreeOSMemory()
	players, devices, methods := st.Counts()
	slog.Info("recovered", "snapshotSeq", stats.SnapshotSeq, "replayed", stats.Replayed, "watermark", st.Watermark().Seq,
		"players", players, "devices", devices, "methods", methods, "duration", stats.Duration)
	m.ReplayedEvents.Store(stats.Replayed)
	m.ReplayMicros.Store(stats.Duration.Microseconds())
	m.SnapshotLoadSeq.Store(stats.SnapshotSeq)

	w := ingest.New(db, st, m, ingest.Config{})
	m.SetQueueDepth(w.QueueDepth)
	loadedSeq := int64(-1)
	if stats.SnapshotSeq > 0 && stats.Replayed == 0 {
		loadedSeq = stats.SnapshotSeq
	}
	writerDone := make(chan struct{})
	go func() {
		w.Run()
		close(writerDone)
	}()

	snapCtx, stopSnapshots := context.WithCancel(context.Background())
	var snapWG sync.WaitGroup
	snap := ingest.NewSnapshotter(w, st, m, cfg.snapshotPath, loadedSeq)
	if cfg.snapshotPath != "" {
		snapWG.Go(func() { snap.Loop(snapCtx, cfg.snapshotInterval) })
	}

	srv.State, srv.Ingest, srv.Projection = st, w, w
	srv.SetReady(true)
	slog.Info("ready")

	select {
	case err = <-errc:
	case <-ctx.Done():
	}
	slog.Info("shutting down")
	finishWriterShutdown(shutdownHTTP, stopSnapshots, snapWG.Wait, w, writerDone, cfg.snapshotPath != "", snap.Take)
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}

type shutdownWriter interface {
	StopRecovery()
	Close()
	Ready() bool
}

func finishWriterShutdown(shutdownHTTP, stopSnapshots, waitSnapshots func(), w shutdownWriter, writerDone <-chan struct{}, snapshotEnabled bool, takeSnapshot func()) {
	w.StopRecovery()
	shutdownHTTP()
	stopSnapshots()
	waitSnapshots()
	w.Close()
	<-writerDone
	if snapshotEnabled && w.Ready() {
		takeSnapshot()
	}
}

// healthcheck is the container healthcheck (distroless has no curl): it
// exits 0 when /health/ready on the local port returns 200.
func healthcheck() int {
	addr := os.Getenv("ADDR")
	if addr == "" {
		addr = ":8080"
	}
	if strings.HasPrefix(addr, ":") {
		addr = "127.0.0.1" + addr
	}
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://" + addr + "/health/ready")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintln(os.Stderr, "not ready:", resp.Status)
		return 1
	}
	return 0
}
