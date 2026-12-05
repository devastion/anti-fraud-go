package integration

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devastion/anti-fraud-go/internal/api"
	"github.com/devastion/anti-fraud-go/internal/ingest"
	"github.com/devastion/anti-fraud-go/internal/sqlitestore"
	"github.com/devastion/anti-fraud-go/internal/state"
)

const r2Hold = "HOLD R2_CASHOUT_WITHOUT_PLAY"

func TestR2DecisionUsesOccurrenceTime(t *testing.T) {
	a := newApp(t)
	req := withdrawal("p", "pm")
	betAt, depositAt, voidAt := t0.Add(time.Minute), t0.Add(2*time.Minute), t0.Add(3*time.Minute)
	a.ingest(t0, []ev{
		deposit("d1", "p", "100.00", "pm", t0),
		void("v", "p", "at-deposit", voidAt), // earlier seq, later occurrence
		bet("future", "p", "100.00", betAt),
		bet("at-deposit", "p", "150.00", depositAt), // before both deposits in seq order
		deposit("d2", "p", "250.00", "pm", depositAt),
		deposit("d3", "p", "150.00", "pm", depositAt),
		deposit("future-only", "other", "10.00", "pm", depositAt),
	})
	a.expectDecision(t0, withdrawal("other", "pm"), "REVIEW R5_NEW_PAYOUT_METHOD")
	a.expectDecision(betAt.Add(-time.Millisecond), req, r2Hold)
	a.expectDecision(betAt, req, "ALLOW")
	a.expectDecision(depositAt, req, "ALLOW")
	a.expectDecision(voidAt.Add(-time.Millisecond), req, "ALLOW")
	a.expectDecision(voidAt, req, r2Hold)
	got := a.decide(voidAt, req)
	if want := "turnover 0.00 EUR below last deposit 150.00 EUR"; len(got.Reasons) != 1 || got.Reasons[0].Detail != want {
		t.Fatalf("reasons = %+v, want detail %q", got.Reasons, want)
	}
	for _, chunk := range []int{1, 4, 100} {
		replayed, _, err := ingest.Recover(t.Context(), a.db, "", chunk)
		if err != nil {
			t.Fatal(err)
		}
		var equal bool
		a.quiesced(func() { equal = state.Equal(a.st, replayed) })
		if !equal {
			t.Fatalf("chunk %d differs after replaying same-time approvals", chunk)
		}
	}
}

func TestR2ExpiredOwnerVoidIsFoundBeforeApplyingBet(t *testing.T) {
	for _, sameBatch := range []bool{false, true} {
		name := "different-batches"
		if sameBatch {
			name = "same-batch"
		}
		t.Run(name, func(t *testing.T) {
			a := newApp(t)
			at := t0.Add(-2 * time.Hour)
			owner := void("owner", "p", "bet", at)
			wrong := void("wrong", "other", "unvoided", at)
			later := []ev{
				deposit("d", "p", "100.00", "pm", t0), // advances clock, expiring both pending voids
				bet("bet", "p", "100.00", t0),
				bet("unvoided", "p", "1.00", t0),
			}
			if sameBatch {
				a.ingest(t0, append([]ev{owner, wrong}, later...))
			} else {
				a.ingest(t0, []ev{owner, wrong})
				a.ingest(t0, later[0])
				if n := a.pendingVoids(); n != 0 {
					t.Fatalf("pending = %d, want expiry before the bet arrives", n)
				}
				a.ingest(t0, later[1:])
			}
			got := a.decide(t0, withdrawal("p", "pm"))
			if want := "turnover 1.00 EUR below last deposit 100.00 EUR"; len(got.Reasons) != 1 || got.Reasons[0].Detail != want {
				t.Fatalf("reasons = %+v, want detail %q", got.Reasons, want)
			}
			for _, chunk := range []int{1, 2, 100} {
				full, _, err := ingest.Recover(context.Background(), a.db, "", chunk)
				if err != nil {
					t.Fatal(err)
				}
				a.quiesced(func() {
					if !state.Equal(a.st, full) {
						t.Fatalf("replay with chunk %d differs from live", chunk)
					}
				})
			}
		})
	}
}

func TestR2DelayedDebitOfPrunedBetSurvivesSnapshotAndReplay(t *testing.T) {
	a := newApp(t)
	req := withdrawal("p", "pm")
	start, voidAt := t0.Add(-20*time.Minute), t0.Add(3*time.Minute)
	a.ingest(start, []ev{deposit("d", "p", "100.00", "pm", start), bet("old", "p", "100.00", start)})
	a.ingest(t0, bet("new", "p", "1.00", t0)) // compacts old before its void is applied
	a.ingest(t0, void("delayed", "p", "old", voidAt))
	if res := a.ingest(t0, void("duplicate", "p", "old", t0)); res != (ingestResult{Duplicates: 1}) {
		t.Fatalf("duplicate void = %+v", res)
	}
	a.expectDecision(voidAt.Add(-time.Millisecond), req, "ALLOW")
	a.expectDecision(voidAt, req, r2Hold)

	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "snapshot.bin")
	before, err := ingest.NewSnapshotter(a.w, a.st, nil, path, -1).Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	restored, stats, err := ingest.Recover(ctx, a.db, path, 1)
	if err != nil || stats.SnapshotSeq != before.Seq || stats.Replayed != 0 {
		t.Fatalf("snapshot recovery: %+v, %v", stats, err)
	}
	v := restored.Acquire("p", "", "pm")
	_, beforeVoid := v.P.TurnoverAt(voidAt.UnixMilli() - 1)
	_, afterVoid := v.P.TurnoverAt(voidAt.UnixMilli())
	v.Release()
	if beforeVoid != 1010000 || afterVoid != 10000 {
		t.Fatalf("restored turnover before/after void = %d/%d, want 1010000/10000", beforeVoid, afterVoid)
	}

	// A later deposit discards the old credit, so the pending debit must not
	// change the new balance when the frontier passes the void.
	newDepositAt := t0.Add(time.Minute)
	a.ingest(t0, []ev{deposit("reset", "p", "10.00", "pm", newDepositAt), bet("reset-bet", "p", "10.00", newDepositAt)})
	muchLater := voidAt.Add(11 * time.Minute)
	a.ingest(muchLater, bet("after-compaction", "p", "1.00", muchLater))
	a.expectDecision(muchLater, req, "ALLOW")
	for _, chunk := range []int{1, 3, 100} {
		full, _, err := ingest.Recover(ctx, a.db, "", chunk)
		if err != nil {
			t.Fatal(err)
		}
		tail, stats, err := ingest.Recover(ctx, a.db, path, chunk)
		if err != nil || stats.SnapshotSeq != before.Seq || stats.Replayed != 3 {
			t.Fatalf("chunk %d snapshot recovery: %+v, %v", chunk, stats, err)
		}
		a.quiesced(func() {
			if !state.Equal(a.st, full) || !state.Equal(full, tail) {
				t.Fatalf("chunk %d: live, full replay and snapshot plus tail differ", chunk)
			}
		})
	}

	// The previous development format also wrote version 6, without the
	// layout marker. It must fall back to full replay, not decode the old body.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const layoutOffset = len("AFGOSNAP") + 4
	data = append(data[:layoutOffset], data[layoutOffset+1:len(data)-4]...)
	data = binary.LittleEndian.AppendUint32(data, crc32.Checksum(data, crc32.MakeTable(crc32.Castagnoli)))
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	legacy, stats, err := ingest.Recover(ctx, a.db, path, 1)
	if err != nil || stats.SnapshotSeq != 0 || stats.SnapshotSkipped == "" || stats.Replayed != before.Seq+3 {
		t.Fatalf("legacy snapshot recovery: %+v, %v", stats, err)
	}
	a.quiesced(func() {
		if !state.Equal(a.st, legacy) {
			t.Fatal("legacy snapshot did not rebuild the same state")
		}
	})
}

func TestR2LateDepositRetainsFrontierBetAfterVoidingRebuiltBet(t *testing.T) {
	a := newApp(t)
	start := t0.Add(-30 * time.Minute)
	a.ingest(start, []ev{
		deposit("d1", "p", "100.00", "pm", start),
		bet("stale", "p", "200.00", start.Add(5*time.Minute)),
	})
	a.ingest(t0, []ev{
		bet("edge", "p", "60.00", t0.Add(-10*time.Minute)), // arrives before F advances; retained at F
		bet("advance", "clock", "1.00", t0),
		deposit("late", "p", "50.00", "pm", start.Add(time.Minute)),
		void("stale-void", "p", "stale", t0),
	})
	a.expectDecision(t0, withdrawal("p", "pm"), "ALLOW")
	a.ingest(t0, void("edge-void", "p", "edge", t0))
	got := a.decide(t0, withdrawal("p", "pm"))
	if want := "turnover 0.00 EUR below last deposit 50.00 EUR"; len(got.Reasons) != 1 || got.Reasons[0].Detail != want {
		t.Fatalf("reasons = %+v, want detail %q", got.Reasons, want)
	}
}

type delayedEventBody struct {
	io.Reader
	reading chan struct{}
	resume  chan struct{}
	started sync.Once
}

func (b *delayedEventBody) Read(p []byte) (int, error) {
	b.started.Do(func() { close(b.reading) })
	<-b.resume
	return b.Reader.Read(p)
}

func TestR2ReceiptTimeBoundarySurvivesEarlierSequenceWithLaterClock(t *testing.T) {
	for _, betFirst := range []bool{false, true} {
		name := "deposit-first"
		if betFirst {
			name = "bet-first"
		}
		t.Run(name, func(t *testing.T) {
			a := newApp(t)
			var clock atomic.Int64
			clock.Store(t0.UnixMilli())
			s := &api.Server{State: a.st, Ingest: a.w, Projection: a.w, Metrics: a.metrics,
				Now: func() time.Time { return time.UnixMilli(clock.Load()) }}
			s.SetReady(true)
			at := t0.Add(-5 * time.Minute)
			events := []ev{deposit("boundary-deposit", "p", "100.00", "pm", at), bet("boundary-bet", "p", "100.00", at)}
			if betFirst {
				events[0], events[1] = events[1], events[0]
			}
			data, err := json.Marshal(events)
			if err != nil {
				t.Fatal(err)
			}
			body := &delayedEventBody{Reader: bytes.NewReader(data), reading: make(chan struct{}), resume: make(chan struct{})}
			var release sync.Once
			unblock := func() { release.Do(func() { close(body.resume) }) }
			defer unblock()
			rec := httptest.NewRecorder()
			completed := make(chan struct{})
			go func() {
				s.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "/events", body))
				close(completed)
			}()
			select {
			case <-body.reading:
			case <-completed:
				t.Fatalf("events handler did not read body: %d %s", rec.Code, rec.Body)
			}
			otherReceipt := t0.Add(time.Millisecond)
			clock.Store(otherReceipt.UnixMilli())
			a.ingest(otherReceipt, bet("future", "p", "1.00", otherReceipt.Add(5*time.Minute)))
			unblock()
			<-completed
			if rec.Code != http.StatusOK {
				t.Fatalf("boundary events: %d %s", rec.Code, rec.Body)
			}
			if late := a.metrics.LateEvents.Load(); late != 0 {
				t.Fatalf("late events = %d, want 0", late)
			}
			a.expectDecision(otherReceipt, withdrawal("p", "pm"), "ALLOW")
			for _, chunk := range []int{1, 2, 100} {
				full, _, err := ingest.Recover(t.Context(), a.db, "", chunk)
				if err != nil {
					t.Fatal(err)
				}
				var equal bool
				a.quiesced(func() { equal = state.Equal(a.st, full) })
				if !equal {
					t.Fatalf("replay with chunk %d differs from live", chunk)
				}
			}
		})
	}
}

func TestR2LateDepositRebuildUsesOnlyEarlierOwnerVoids(t *testing.T) {
	a := newApp(t)
	start, future := t0.Add(-20*time.Minute), t0.Add(time.Minute)
	req := withdrawal("p", "pm")
	a.ingest(start, []ev{
		bet("future-void-bet", "p", "60.00", start),
		bet("already-void-bet", "p", "900.00", start),
		bet("later-seq-void-bet", "p", "50.00", start),
		void("already-void", "p", "already-void-bet", start),
	})
	a.ingest(t0, []ev{
		void("future-void", "p", "future-void-bet", future),
		void("wrong-owner", "other", "later-seq-void-bet", start),
		deposit("late", "p", "100.00", "pm", start),
	})
	a.expectDecision(t0, req, "ALLOW") // 110, not 1010 or 50
	a.expectDecision(future, req, r2Hold)
	path := filepath.Join(t.TempDir(), "late-turnover.snap")
	if _, err := ingest.NewSnapshotter(a.w, a.st, nil, path, -1).Snapshot(); err != nil {
		t.Fatal(err)
	}

	// Full replay must not see the later-sequence void while rebuilding the
	// deposit, even though its occurrence is much earlier than the deposit row.
	a.ingest(t0, void("later-seq-void", "p", "later-seq-void-bet", start))
	got := a.decide(t0, req)
	if want := "turnover 60.00 EUR below last deposit 100.00 EUR"; len(got.Reasons) != 1 || got.Reasons[0].Detail != want {
		t.Fatalf("reasons = %+v, want detail %q", got.Reasons, want)
	}
	for _, chunk := range []int{1, 100} {
		full, _, err := ingest.Recover(t.Context(), a.db, "", chunk)
		if err != nil {
			t.Fatal(err)
		}
		tail, _, err := ingest.Recover(t.Context(), a.db, path, chunk)
		if err != nil {
			t.Fatal(err)
		}
		var equal bool
		a.quiesced(func() { equal = state.Equal(a.st, full) && state.Equal(full, tail) })
		if !equal {
			t.Fatalf("chunk %d: recovered projections differ from live", chunk)
		}
	}
}

type turnoverCountingLog struct {
	*sqlitestore.Store
	seqs []int64
}

func (l *turnoverCountingLog) StreamTurnoverBets(ctx context.Context, r state.TurnoverRange, visit func(state.TurnoverBet)) error {
	l.seqs = append(l.seqs, r.BeforeSeq)
	return l.Store.StreamTurnoverBets(ctx, r, visit)
}

func TestR2PreflightOnlyRebuildsSequenceWinners(t *testing.T) {
	a := newApp(t)
	a.ingest(t0, []ev{
		deposit("low-heap-root", "p", "10.00", "pm", t0.Add(-21*time.Minute)),
		deposit("settling-winner", "p", "10.00", "pm", t0.Add(-13*time.Minute)),
		bet("eligible", "p", "100.00", t0.Add(-11*time.Minute)),
		bet("advance", "clock", "1.00", t0),
	})
	var dominated []ev
	for i := range 64 {
		dominated = append(dominated, deposit(fmt.Sprintf("dominated-%d", i), "p", "999.00", "pm",
			t0.Add(-20*time.Minute+time.Duration(i)*time.Second)))
	}
	a.ingest(t0, dominated)
	firstLate := int64(4 + len(dominated) + 1)
	secondLate := firstLate + 1
	voidAt := t0.Add(time.Minute)
	a.ingest(t0, []ev{
		deposit("genuine-first", "p", "200.00", "pm", t0.Add(-12*time.Minute)),
		deposit("genuine-second", "p", "200.00", "pm", t0.Add(-11*time.Minute)),
		deposit("same-time-amount", "p", "100.00", "pm", t0.Add(-11*time.Minute)),
		void("after-winner", "p", "eligible", voidAt),
	})
	a.expectDecision(t0, withdrawal("p", "pm"), "ALLOW")
	a.expectDecision(voidAt, withdrawal("p", "pm"), r2Hold)
	for _, chunk := range []int{1, 3, 4, 100} {
		log := &turnoverCountingLog{Store: a.db}
		st, _, err := ingest.Recover(t.Context(), log, "", chunk)
		if err != nil {
			t.Fatal(err)
		}
		want := []int64{secondLate}
		if (firstLate-1)/int64(chunk) != (secondLate-1)/int64(chunk) {
			// The first result is needed at its own batch cut, but must not
			// cause any queries for the approvals dominated by the heap winner.
			want = []int64{firstLate, secondLate}
		}
		if !slices.Equal(log.seqs, want) {
			t.Fatalf("chunk %d: rebuild sequences %v, want %v", chunk, log.seqs, want)
		}
		var equal bool
		a.quiesced(func() { equal = state.Equal(a.st, st) })
		if !equal {
			t.Fatalf("chunk %d: replay differs from live", chunk)
		}
		frontier := t0.Add(-9 * time.Minute).UnixMilli() // last void advanced clock by 1m
		if st.WithdrawalTimeExact(frontier-1) || !st.WithdrawalTimeExact(frontier) {
			t.Fatalf("chunk %d: replay did not restore the inclusive frontier", chunk)
		}
	}
}
