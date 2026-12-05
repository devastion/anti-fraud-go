package state_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"hash/crc32"
	"os"
	"path/filepath"
	"testing"

	"github.com/devastion/anti-fraud-go/internal/ingest"
	"github.com/devastion/anti-fraud-go/internal/state"
)

type approvalLog []state.Event

func (l approvalLog) StreamEvents(_ context.Context, after int64, fn func(int64, *state.Event) error) error {
	for i := range l {
		if int64(i+1) > after {
			if err := fn(int64(i+1), &l[i]); err != nil {
				return err
			}
		}
	}
	return nil
}
func (approvalLog) LookupBets(context.Context, []string) (map[string]state.BetRef, error) {
	return nil, nil
}

func (approvalLog) LookupPriorVoids(context.Context, []state.BetKey) (map[string]int64, error) {
	return nil, nil
}

func (approvalLog) StreamTurnoverBets(context.Context, state.TurnoverRange, func(state.TurnoverBet)) error {
	return nil
}
func (l approvalLog) WatermarkAt(_ context.Context, seq int64) (state.Watermark, bool, error) {
	if seq < 1 || seq > int64(len(l)) {
		return state.Watermark{}, false, nil
	}
	e := l[seq-1]
	return state.Watermark{Seq: seq, EventID: e.EventID, OccurredAt: e.OccurredAt}, true, nil
}
func TestApprovalSnapshotAndReplay(t *testing.T) {
	ctx := context.Background()
	log := approvalLog{
		{EventID: "1", PlayerID: "p", Type: state.EventDepositApproved, PaymentMethodID: "pm", OccurredAt: 100},
		{EventID: "2", PlayerID: "p", Type: state.EventDepositApproved, PaymentMethodID: "pm", OccurredAt: 0},
	}
	original, _, err := ingest.Recover(ctx, log, "", 1)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := original.WriteSnapshot(&buf); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "snapshot")
	for _, version := range []uint32{state.SnapshotVersion, 4, 5} {
		data := bytes.Clone(buf.Bytes())
		binary.LittleEndian.PutUint32(data[8:], version)
		binary.LittleEndian.PutUint32(data[len(data)-4:], crc32.Checksum(data[:len(data)-4], crc32.MakeTable(crc32.Castagnoli)))
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		restored, stats, err := ingest.Recover(ctx, log, path, 1)
		if err != nil {
			t.Fatal(err)
		}
		if version == state.SnapshotVersion && (stats.Replayed != 0 || stats.SnapshotSkipped != "") {
			t.Fatalf("current: %+v", stats)
		}
		if version != state.SnapshotVersion && (stats.Replayed != 2 || stats.SnapshotSkipped == "") {
			t.Fatalf("version %d: %+v", version, stats)
		}
		v := restored.Acquire("p", "", "pm")
		if v.P == nil || !v.PMKnown || v.P.HasApprovedPMAt(v.PM, -1) || !v.P.HasApprovedPMAt(v.PM, 0) {
			v.Release()
			t.Fatalf("version %d lost approval time", version)
		}
		v.Release()
	}
}
