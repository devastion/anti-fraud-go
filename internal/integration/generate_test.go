package integration

import (
	"context"
	"net/http"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/devastion/anti-fraud-go/internal/gen"
)

func TestGeneratedDataSetLoadsAndVerifies(t *testing.T) {
	dsn := newDatabase(t)
	ctx := context.Background()
	manifestPath := filepath.Join(t.TempDir(), "manifest.json")
	cmd := exec.Command("go", "run", "github.com/devastion/anti-fraud-go/cmd/generate", "--db", dsn, "--manifest", manifestPath, "--players", "3000", "--events", "40000", "--days", "90", "--seed", "42")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate: %v\n%s", err, out)
	}
	m, err := gen.ReadManifest(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	db := openSQL(t, dsn)
	const eventCount = 40000
	var n, minSeq, maxSeq, outOfOrder int64
	if err := db.QueryRowContext(ctx, `SELECT count(*), min(seq), max(seq) FROM events`).Scan(&n, &minSeq, &maxSeq); err != nil {
		t.Fatal(err)
	}
	if n != int64(eventCount) || minSeq != 1 || maxSeq != n {
		t.Fatalf("count %d, seq %d..%d; want %d rows with seq 1..%d", n, minSeq, maxSeq, eventCount, eventCount)
	}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM (
		SELECT occurred_at < lag(occurred_at) OVER (ORDER BY seq) AS back FROM events) s WHERE back = 1`).Scan(&outOfOrder); err != nil {
		t.Fatal(err)
	}
	if outOfOrder != 0 {
		t.Fatalf("%d rows have an earlier occurred_at than the previous seq", outOfOrder)
	}

	// A second generator invocation must refuse the existing log without changing it.
	retry := exec.Command("go", "run", "github.com/devastion/anti-fraud-go/cmd/generate", "--db", dsn, "--manifest", manifestPath, "--players", "3000", "--events", "40000")
	if out, err := retry.CombinedOutput(); err == nil {
		t.Fatalf("generator overwrote existing database: %s", out)
	}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM events`).Scan(&n); err != nil || n != eventCount {
		t.Fatalf("existing log after retry: count=%d, err=%v", n, err)
	}

	p := startServer(t, dsn, "")
	p.recovery(0, int64(eventCount))
	ctxWait, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	client := &http.Client{Timeout: 10 * time.Second}
	if err := gen.WaitReady(ctxWait, client, p.url); err != nil {
		t.Fatal(err)
	}
	for _, r := range gen.Verify(ctx, client, p.url, m) {
		if !r.OK() {
			t.Errorf("%s (%s): got %v (err %v), want %v", r.Case.Name, r.Case.About, r.Got, r.Err, r.Case.Expected)
		}
	}
}
