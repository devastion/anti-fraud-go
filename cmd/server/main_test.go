package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"os"
	"path/filepath"
	"testing"

	"github.com/devastion/anti-fraud-go/internal/sqlitestore"
)

func TestSnapshotCannotAliasDatabase(t *testing.T) {
	d := t.TempDir()
	db := filepath.Join(d, "events.db")
	if err := os.WriteFile(db, []byte("log"), 0600); err != nil {
		t.Fatal(err)
	}
	snap := filepath.Join(d, "snapshot")
	if err := os.Symlink(db, snap+".tmp"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SQLITE_PATH", db)
	t.Setenv("SNAPSHOT_PATH", snap)
	if _, err := loadConfig(); err == nil {
		t.Fatal("accepted snapshot tmp alias")
	}
}

type fakeShutdownWriter struct {
	ready    bool
	closed   bool
	canceled bool
}

func (w *fakeShutdownWriter) StopRecovery() { w.canceled = true }
func (w *fakeShutdownWriter) Close()        { w.closed = true }
func (w *fakeShutdownWriter) Ready() bool   { return w.ready }

func TestFinishWriterShutdownSkipsUnavailableSnapshot(t *testing.T) {
	for _, ready := range []bool{false, true} {
		w := &fakeShutdownWriter{ready: ready}
		done := make(chan struct{})
		close(done)
		stopped, waited, taken := false, false, false
		finishWriterShutdown(func() {
			if !w.canceled {
				t.Error("HTTP shutdown before recovery canceled")
			}
		}, func() { stopped = true }, func() {
			if !w.canceled {
				t.Error("snapshot join before recovery canceled")
			}
			if !stopped {
				t.Error("wait before stop")
			}
			waited = true
		}, w, done, true, func() {
			if !w.closed || !waited {
				t.Error("snapshot before drain")
			}
			taken = true
		})
		if !w.closed || taken != ready {
			t.Fatalf("ready=%v closed=%v snapshot=%v", ready, w.closed, taken)
		}
	}
}

func TestServeOffersLivenessWhileSQLiteOpenIsBlocked(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	cfg := config{addr: ln.Addr().String(), dsn: filepath.Join(t.TempDir(), "events.db")}
	opening, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	finished := make(chan error, 1)
	go func() {
		finished <- serve(ctx, cfg, ln, func(ctx context.Context, path string) (*sqlitestore.Store, error) {
			close(opening)
			select {
			case <-release:
				return sqlitestore.Open(ctx, path) // runs the schema/index creation
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
	}()
	select {
	case <-opening:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	client := &http.Client{Timeout: time.Second}
	defer client.CloseIdleConnections()
	status := func(method, path, body string) (int, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, "http://"+cfg.addr+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		data, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return res.StatusCode, string(data)
	}
	if got, _ := status("GET", "/health/live", ""); got != http.StatusOK {
		t.Fatalf("liveness while SQLite is blocked = %d, want 200", got)
	}
	if got, _ := status("GET", "/health/ready", ""); got != http.StatusServiceUnavailable {
		t.Fatalf("readiness while SQLite is blocked = %d, want 503", got)
	}
	if got, body := status("POST", "/decisions", `{"action":"BONUS_CLAIM","playerId":"p"}`); got != http.StatusServiceUnavailable || !strings.Contains(body, `"NOT_READY"`) {
		t.Fatalf("decision while SQLite is blocked = %d %s, want 503 NOT_READY", got, body)
	}
	unblock()
	for {
		if got, _ := status("GET", "/health/ready", ""); got == http.StatusOK {
			break
		}
		select {
		case err := <-finished:
			t.Fatalf("server stopped instead of becoming ready: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
}
