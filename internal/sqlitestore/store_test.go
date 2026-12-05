package sqlitestore

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/devastion/anti-fraud-go/internal/state"
)

func TestConflictingVoidThenReusedIDAndNestedLookup(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	events := []state.Event{
		{EventID: "first", PlayerID: "p", Type: state.EventBetVoided, OccurredAt: 1, VoidedEventID: "bet"},
		{EventID: "reused", PlayerID: "p", Type: state.EventBetVoided, OccurredAt: 2, VoidedEventID: "bet"},
		{EventID: "reused", PlayerID: "p", Type: state.EventPasswordReset, OccurredAt: 3},
	}
	got, err := s.InsertEvents(ctx, events)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Index != 0 || got[1].Index != 2 {
		t.Fatalf("inserted: %+v", got)
	}
	count := 0
	err = s.StreamEvents(ctx, 0, func(_ int64, e *state.Event) error { count++; _, err := s.LookupBets(ctx, []string{"bet"}); return err })
	if err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("count=%d", count)
	}
	mark, ok, err := s.WatermarkAt(ctx, got[1].Seq)
	if err != nil || !ok || mark.EventID != "reused" || mark.OccurredAt != 3 {
		t.Fatalf("watermark=%+v %v %v", mark, ok, err)
	}
}

func TestLegacyVoidIndexMigrationPreservesEvents(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(ctx, `CREATE TABLE events (seq INTEGER PRIMARY KEY AUTOINCREMENT, event_id TEXT NOT NULL UNIQUE, player_id TEXT NOT NULL, type INTEGER NOT NULL, occurred_at INTEGER NOT NULL, amount_e4 INTEGER, amount_eur_e4 INTEGER, currency TEXT, device_id TEXT, ip TEXT, payment_method_id TEXT, voided_event_id TEXT);
 CREATE UNIQUE INDEX events_one_void_per_bet ON events(voided_event_id) WHERE type = 8;
 INSERT INTO events(seq,event_id,player_id,type,occurred_at,voided_event_id) VALUES(42,'old','other',8,123,'bet');`)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.InsertEvents(ctx, []state.Event{{EventID: "owner", PlayerID: "owner", Type: state.EventBetVoided, OccurredAt: 124, VoidedEventID: "bet"}, {EventID: "duplicate", PlayerID: "owner", Type: state.EventBetVoided, OccurredAt: 125, VoidedEventID: "bet"}})
	if err != nil || len(got) != 1 || got[0].Seq <= 42 {
		t.Fatalf("inserted %+v, err %v", got, err)
	}
	var ids []string
	var seqs []int64
	err = s.StreamEvents(ctx, 0, func(seq int64, e *state.Event) error {
		ids = append(ids, e.EventID)
		seqs = append(seqs, seq)
		return nil
	})
	if err != nil || len(ids) != 2 || ids[0] != "old" || seqs[0] != 42 || ids[1] != "owner" {
		t.Fatalf("events %v seqs %v err %v", ids, seqs, err)
	}
}
