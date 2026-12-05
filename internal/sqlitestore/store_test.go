package sqlitestore

import (
	"context"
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
