package integration

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/devastion/anti-fraud-go/internal/ingest"
	"github.com/devastion/anti-fraud-go/internal/state"
)

// Each test sets up a deposit of 100 EUR, so R2 fires once turnover drops below 100.

func TestVoidAfterBetRemovesTurnover(t *testing.T) {
	a := newApp(t)
	now := t0
	a.ingest(now, deposit("dep", "p1", "100.00", "pm1", now.Add(-3*time.Minute)))
	a.ingest(now, bet("b1", "p1", "100.00", now.Add(-2*time.Minute)))
	a.expectDecision(now, withdrawal("p1", "pm1"), "ALLOW")

	a.ingest(now, void("v1", "p1", "b1", now.Add(-time.Minute)))
	a.expectDecision(now, withdrawal("p1", "pm1"), "HOLD R2_CASHOUT_WITHOUT_PLAY")
}

func TestVoidBeforeBetIsPending(t *testing.T) {
	a := newApp(t)
	now := t0
	a.ingest(now, deposit("dep", "p1", "100.00", "pm1", now.Add(-3*time.Minute)))
	a.ingest(now, void("v1", "p1", "b1", now.Add(-time.Minute)))
	a.ingest(now, bet("b1", "p1", "100.00", now.Add(-2*time.Minute)))
	a.expectDecision(now, withdrawal("p1", "pm1"), "HOLD R2_CASHOUT_WITHOUT_PLAY")
	if n := a.pendingVoids(); n != 0 {
		t.Fatalf("pending voids = %d, want 0 after the bet arrived", n)
	}
}

func TestVoidBeforeBetInSameBatch(t *testing.T) {
	a := newApp(t)
	now := t0
	a.ingest(now, []ev{
		deposit("dep", "p1", "100.00", "pm1", now.Add(-3*time.Minute)),
		void("v1", "p1", "b1", now.Add(-time.Minute)),
		bet("b1", "p1", "100.00", now.Add(-2*time.Minute)),
	})
	a.expectDecision(now, withdrawal("p1", "pm1"), "HOLD R2_CASHOUT_WITHOUT_PLAY")
}

func TestVoidOfBetNoLongerInMemoryIsLookedUp(t *testing.T) {
	a := newApp(t)
	start := t0.Add(-20 * time.Minute)
	a.ingest(start, deposit("dep", "p1", "100.00", "pm1", start))
	a.ingest(start, bet("b1", "p1", "100.00", start.Add(time.Second)))

	// 20 minutes later a new bet prunes b1 from the recent-bets window.
	now := t0
	a.ingest(now, bet("b2", "p1", "1.00", now))
	a.expectDecision(now, withdrawal("p1", "pm1"), "ALLOW")

	// b1 must be found in SQLite; its amount leaves turnover at 1.
	a.ingest(now, void("v1", "p1", "b1", now))
	a.expectDecision(now, withdrawal("p1", "pm1"), "HOLD R2_CASHOUT_WITHOUT_PLAY")
	if n := a.pendingVoids(); n != 0 {
		t.Fatalf("pending voids = %d, want 0", n)
	}
}

func TestSecondVoidOfSameBetIsDuplicate(t *testing.T) {
	a := newApp(t)
	now := t0
	a.ingest(now, []ev{
		deposit("dep", "p1", "100.00", "pm1", now.Add(-3*time.Minute)),
		bet("b1", "p1", "50.00", now.Add(-2*time.Minute)),
		bet("b2", "p1", "100.00", now.Add(-2*time.Minute)),
	})
	if res := a.ingest(now, void("v1", "p1", "b1", now.Add(-time.Minute))); res.Accepted != 1 {
		t.Fatalf("first void: got %+v", res)
	}
	// Turnover is now exactly 100: no R2.
	a.expectDecision(now, withdrawal("p1", "pm1"), "ALLOW")

	// A different eventId voiding the same bet hits the partial unique index.
	if res := a.ingest(now, void("v2", "p1", "b1", now)); res != (ingestResult{Duplicates: 1}) {
		t.Fatalf("second void: got %+v, want 1 duplicate", res)
	}
	// Two voids of the same bet in one batch: one is a duplicate.
	a.ingest(now, bet("b3", "p1", "10.00", now))
	if res := a.ingest(now, []ev{void("v3", "p1", "b3", now), void("v4", "p1", "b3", now)}); res != (ingestResult{Accepted: 1, Duplicates: 1}) {
		t.Fatalf("voids in one batch: got %+v", res)
	}
	a.expectDecision(now, withdrawal("p1", "pm1"), "ALLOW")
	if n := a.countEvents("type = 8"); n != 2 {
		t.Fatalf("voids in db = %d, want 2", n)
	}
}

func TestVoidOfAnotherPlayersBetIsIgnored(t *testing.T) {
	a := newApp(t)
	now := t0
	a.ingest(now, []ev{
		deposit("dep", "p1", "100.00", "pm1", now.Add(-3*time.Minute)),
		bet("b1", "p1", "100.00", now.Add(-2*time.Minute)),
	})
	a.ingest(now, void("v1", "p2", "b1", now.Add(-time.Minute)))
	a.expectDecision(now, withdrawal("p1", "pm1"), "ALLOW")
	if n := a.pendingVoids(); n != 0 {
		t.Fatalf("pending voids = %d, want 0 (bet exists, belongs to p1)", n)
	}
}

func TestVoidOfBetBeforeLastDepositKeepsTurnover(t *testing.T) {
	a := newApp(t)
	now := t0
	a.ingest(now, []ev{
		bet("b0", "p1", "500.00", now.Add(-4*time.Minute)),
		deposit("dep", "p1", "100.00", "pm1", now.Add(-3*time.Minute)),
		bet("b1", "p1", "100.00", now.Add(-2*time.Minute)),
	})
	a.ingest(now, void("v0", "p1", "b0", now.Add(-time.Minute)))
	a.expectDecision(now, withdrawal("p1", "pm1"), "ALLOW")
}

func TestCrossPlayerVoidsReplayAndSnapshot(t *testing.T) {
	for _, order := range []struct {
		name    string
		players []string
	}{
		{"wrong-first", []string{"p2", "p1"}}, {"owner-first", []string{"p1", "p2"}},
	} {
		t.Run(order.name, func(t *testing.T) {
			a := newApp(t)
			a.ingest(t0, deposit("dep", "p1", "100.00", "pm", t0))
			for i, p := range order.players {
				id := []string{"v1", "v2"}[i]
				if got := a.ingest(t0, void(id, p, "b", t0)); got.Accepted != 1 {
					t.Fatalf("void: %+v", got)
				}
			}
			if n := a.pendingVoids(); n != 2 {
				t.Fatalf("pending=%d", n)
			}
			path := filepath.Join(t.TempDir(), "snapshot")
			if _, err := ingest.NewSnapshotter(a.w, a.st, nil, path, -1).Snapshot(); err != nil {
				t.Fatal(err)
			}
			a.ingest(t0, bet("b", "p1", "100.00", t0))
			if n := a.pendingVoids(); n != 0 {
				t.Fatalf("pending after bet=%d", n)
			}
			a.expectDecision(t0, withdrawal("p1", "pm"), "HOLD R2_CASHOUT_WITHOUT_PLAY")
			for _, chunk := range []int{1, 3, 0} {
				full, _, err := ingest.Recover(context.Background(), a.db, "", chunk)
				if err != nil {
					t.Fatal(err)
				}
				snap, _, err := ingest.Recover(context.Background(), a.db, path, chunk)
				if err != nil {
					t.Fatal(err)
				}
				a.quiesced(func() {
					if !state.Equal(full, a.st) || !state.Equal(snap, a.st) {
						t.Fatalf("chunk %d differs", chunk)
					}
				})
			}
		})
	}
}

func TestWrongPlayerVoidDoesNotSuppressOwner(t *testing.T) {
	for _, before := range []bool{false, true} {
		t.Run(fmt.Sprintf("bet-before-voids-%v", before), func(t *testing.T) {
			a := newApp(t)
			a.ingest(t0, deposit("dep", "p1", "100.00", "pm", t0))
			if before {
				a.ingest(t0, bet("b", "p1", "100.00", t0))
			}
			a.ingest(t0, void("wrong", "p2", "b", t0))
			if !before {
				a.ingest(t0, bet("b", "p1", "100.00", t0))
				if a.pendingVoids() != 0 {
					t.Fatal("wrong candidate retained")
				}
			}
			a.expectDecision(t0, withdrawal("p1", "pm"), "ALLOW")
			if got := a.ingest(t0, void("owner", "p1", "b", t0)); got.Accepted != 1 {
				t.Fatalf("owner void: %+v", got)
			}
			a.expectDecision(t0, withdrawal("p1", "pm"), "HOLD R2_CASHOUT_WITHOUT_PLAY")
		})
	}
}

func TestCrossPlayerVoidsAndBetInOneBatch(t *testing.T) {
	a := newApp(t)
	got := a.ingest(t0, []ev{
		deposit("dep", "p1", "100.00", "pm", t0),
		void("wrong", "p2", "b", t0),
		void("owner", "p1", "b", t0),
		bet("b", "p1", "100.00", t0),
	})
	if got.Accepted != 4 {
		t.Fatalf("batch: %+v", got)
	}
	if n := a.pendingVoids(); n != 0 {
		t.Fatalf("pending=%d", n)
	}
	a.expectDecision(t0, withdrawal("p1", "pm"), "HOLD R2_CASHOUT_WITHOUT_PLAY")
}
