package ingest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/devastion/anti-fraud-go/internal/money"
	"github.com/devastion/anti-fraud-go/internal/sqlitestore"
	"github.com/devastion/anti-fraud-go/internal/state"
)

// fakeLog mimics the INSERT ... ON CONFLICT DO NOTHING semantics in memory.
// If block is set, InsertEvents waits until it is closed. If err is set,
// InsertEvents fails, after committing the events if commitOnErr is set.
type fakeLog struct {
	mu            sync.Mutex
	seq           int64
	ids           map[string]bool
	logged        []loggedEvent
	block         chan struct{}
	err           error
	commitOnErr   bool
	lookupErr     error
	priorVoidErr  error
	streamErr     error
	streamCalled  chan struct{}
	insertStarted chan struct{}
	streamBlock   bool
}

type loggedEvent struct {
	seq int64
	ev  state.Event
}

func (f *fakeLog) InsertEvents(_ context.Context, events []state.Event) ([]state.Inserted, error) {
	if f.insertStarted != nil {
		select {
		case f.insertStarted <- struct{}{}:
		default:
		}
	}
	if f.block != nil {
		<-f.block
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil && !f.commitOnErr {
		return nil, f.err
	}
	var out []state.Inserted
	for i, ev := range events {
		if f.ids[ev.EventID] {
			continue
		}
		f.ids[ev.EventID] = true
		f.seq++
		f.logged = append(f.logged, loggedEvent{f.seq, ev})
		out = append(out, state.Inserted{Seq: f.seq, EventID: ev.EventID, Index: i})
	}
	if f.err != nil {
		return nil, f.err
	}
	return out, nil
}

func (f *fakeLog) LookupBets(context.Context, []string) (map[string]state.BetRef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return nil, f.lookupErr
}

func (f *fakeLog) LookupPriorVoids(context.Context, []state.BetKey) (map[string]int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return nil, f.priorVoidErr
}

func (*fakeLog) StreamTurnoverBets(context.Context, state.TurnoverRange, func(state.TurnoverBet)) error {
	return nil
}

func (f *fakeLog) StreamEvents(ctx context.Context, after int64, fn func(int64, *state.Event) error) error {
	f.mu.Lock()
	logged := slices.Clone(f.logged)
	err := f.streamErr
	called := f.streamCalled
	block := f.streamBlock
	f.mu.Unlock()
	if called != nil {
		select {
		case called <- struct{}{}:
		default:
		}
	}
	if block {
		<-ctx.Done()
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	for _, l := range logged {
		if l.seq > after {
			if err := fn(l.seq, &l.ev); err != nil {
				return err
			}
		}
	}
	return nil
}

func startWriter(t *testing.T, log *fakeLog, cfg Config) *Writer {
	t.Helper()
	return startWriterWithState(t, log, state.New(), cfg)
}

func startWriterWithState(t *testing.T, log *fakeLog, st *state.State, cfg Config) *Writer {
	t.Helper()
	if log.ids == nil {
		log.ids = map[string]bool{}
	}
	w := New(log, st, nil, cfg)
	done := make(chan struct{})
	go func() {
		w.Run()
		close(done)
	}()
	t.Cleanup(func() {
		w.Close()
		<-done
	})
	return w
}

func bets(ids ...string) []state.Event {
	out := make([]state.Event, len(ids))
	for i, id := range ids {
		out[i] = state.Event{EventID: id, PlayerID: "p1", Type: state.EventBet, OccurredAt: 1,
			AmountE4: 10000, AmountEURE4: 10000, Currency: money.EUR}
	}
	return out
}

func TestSubmitCountsDuplicatesWithinAndAcrossRequests(t *testing.T) {
	w := startWriter(t, &fakeLog{}, Config{})
	ctx := context.Background()
	res, err := w.Submit(ctx, bets("a", "b", "a"), 1)
	if err != nil || res != (Result{Accepted: 2, Duplicates: 1}) {
		t.Fatalf("got %+v, %v", res, err)
	}
	res, err = w.Submit(ctx, bets("b", "c"), 1)
	if err != nil || res != (Result{Accepted: 1, Duplicates: 1}) {
		t.Fatalf("got %+v, %v", res, err)
	}
	if d := w.QueueDepth(); d != 0 {
		t.Fatalf("queue depth = %d after acknowledgement, want 0", d)
	}
}

func TestSubmitUsesInsertedInputIndex(t *testing.T) {
	ctx := context.Background()
	log, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	st := state.New()
	w := New(log, st, nil, Config{})
	done := make(chan struct{})
	go func() { w.Run(); close(done) }()
	defer func() { w.Close(); <-done }()
	events := []state.Event{
		{EventID: "v", PlayerID: "p", Type: state.EventBetVoided, OccurredAt: 1, VoidedEventID: "bet"},
		{EventID: "reused", PlayerID: "p", Type: state.EventBetVoided, OccurredAt: 2, VoidedEventID: "bet"},
		{EventID: "reused", PlayerID: "p", Type: state.EventPasswordReset, OccurredAt: 3},
	}
	res, err := w.Submit(ctx, events, 3)
	if err != nil || res != (Result{Accepted: 2, Duplicates: 1}) {
		t.Fatalf("result = %+v, %v", res, err)
	}
	if mark := st.Watermark(); mark.EventID != "reused" || mark.OccurredAt != 3 {
		t.Fatalf("watermark = %+v", mark)
	}
}

func TestSubmitRejectsWhenQueueIsFull(t *testing.T) {
	log := &fakeLog{block: make(chan struct{})}
	w := startWriter(t, log, Config{QueueCapacity: 3, FlushInterval: time.Millisecond})
	ctx := context.Background()

	errc := make(chan error, 1)
	go func() {
		_, err := w.Submit(ctx, bets("a", "b", "c"), 1)
		errc <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for w.QueueDepth() != 3 {
		if time.Now().After(deadline) {
			t.Fatal("first request was never queued")
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := w.Submit(ctx, bets("d"), 1); !errors.Is(err, ErrOverloaded) {
		t.Fatalf("got %v, want ErrOverloaded", err)
	}
	if d := w.QueueDepth(); d != 3 {
		t.Fatalf("rejected request changed queue depth to %d", d)
	}
	close(log.block)
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	if _, err := w.Submit(ctx, bets("d"), 1); err != nil {
		t.Fatalf("after drain: %v", err)
	}
}

func TestSubmitReportsFlushErrors(t *testing.T) {
	w := startWriter(t, &fakeLog{err: errors.New("db down")}, Config{})
	if _, err := w.Submit(context.Background(), bets("a"), 1); err == nil {
		t.Fatal("want an error")
	}
	if d := w.QueueDepth(); d != 0 {
		t.Fatalf("queue depth = %d, want 0", d)
	}
}

func TestSubmitAfterCloseFails(t *testing.T) {
	w := New(&fakeLog{ids: map[string]bool{}}, state.New(), nil, Config{})
	w.Close()
	w.Run() // returns immediately: the queue is closed and empty
	if _, err := w.Submit(context.Background(), bets("a"), 1); !errors.Is(err, ErrClosed) {
		t.Fatalf("got %v, want ErrClosed", err)
	}
}

func TestFailedFlushThatCommittedIsCaughtUpBeforeTheNextFlush(t *testing.T) {
	log := &fakeLog{err: errors.New("connection lost after commit"), commitOnErr: true, streamErr: errors.New("blocked replay")}
	st := state.New()
	w := startWriterWithState(t, log, st, Config{})
	ctx := context.Background()
	if _, err := w.Submit(ctx, bets("a", "b"), 1); err == nil {
		t.Fatal("want the flush error")
	}
	if seq := st.Watermark().Seq; seq != 0 {
		t.Fatalf("watermark = %d after a failed flush, want 0", seq)
	}

	log.mu.Lock()
	log.err = nil
	log.streamErr = nil
	log.mu.Unlock()
	waitReady(t, w)
	// The client retries a and b and sends c: a and b are duplicates now, but
	// the catch-up applies them before c.
	res, err := w.Submit(ctx, bets("a", "b", "c"), 1)
	if err != nil || res != (Result{Accepted: 1, Duplicates: 2}) {
		t.Fatalf("got %+v, %v", res, err)
	}
	if m := st.Watermark(); m.Seq != 3 || m.EventID != "c" {
		t.Fatalf("watermark = %d %q, want 3 \"c\"", m.Seq, m.EventID)
	}
	v := st.Acquire("p1", "", "")
	defer v.Release()
	if v.P == nil || len(v.P.RecentBets) != 3 {
		t.Fatalf("player state = %+v, want 3 bets", v.P)
	}
}

func TestSnapshotIsAConsistentCutAndSkipsWhenUnchanged(t *testing.T) {
	log := &fakeLog{}
	st := state.New()
	w := startWriterWithState(t, log, st, Config{})
	ctx := context.Background()
	if _, err := w.Submit(ctx, bets("a", "b"), 1); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "snapshot.bin")
	snap := NewSnapshotter(w, st, nil, path, -1)
	info, err := snap.Snapshot()
	if err != nil || info.Skipped || info.Seq != 2 || info.Bytes == 0 {
		t.Fatalf("got %+v, %v", info, err)
	}
	if _, err := os.Stat(path + ".tmp"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary file left behind: %v", err)
	}
	if info, err := snap.Snapshot(); err != nil || !info.Skipped {
		t.Fatalf("second snapshot = %+v, %v; want skipped", info, err)
	}
	loaded, err := state.LoadSnapshot(path)
	if err != nil {
		t.Fatal(err)
	}
	if !state.Equal(loaded, st) {
		t.Fatal("loaded snapshot differs from the live state")
	}

	if _, err := w.Submit(ctx, bets("c"), 1); err != nil {
		t.Fatal(err)
	}
	if info, err := snap.Snapshot(); err != nil || info.Skipped || info.Seq != 3 {
		t.Fatalf("third snapshot = %+v, %v", info, err)
	}
}

func TestPauseAfterRunReturnedRunsDirectly(t *testing.T) {
	w := New(&fakeLog{ids: map[string]bool{}}, state.New(), nil, Config{})
	w.Close()
	w.Run()
	ran := false
	if err := w.Pause(func() error { ran = true; return nil }); err != nil || !ran {
		t.Fatalf("ran = %v, err = %v", ran, err)
	}
}

func TestReplayIsIndependentOfChunkSize(t *testing.T) {
	log := &fakeLog{ids: map[string]bool{}}
	var events []state.Event
	for i := range 50 {
		p := "p" + string(rune('a'+i%5))
		events = append(events, state.Event{EventID: "e" + string(rune('A'+i)), PlayerID: p, Type: state.EventBet,
			OccurredAt: int64(i) * 60_000, AmountE4: 10000, AmountEURE4: 10000, Currency: money.EUR})
	}
	if _, err := log.InsertEvents(context.Background(), events); err != nil {
		t.Fatal(err)
	}
	ref := state.New()
	if _, err := Replay(context.Background(), log, ref, 1000); err != nil {
		t.Fatal(err)
	}
	for _, chunk := range []int{1, 3, 7} {
		st := state.New()
		n, err := Replay(context.Background(), log, st, chunk)
		if err != nil || n != 50 {
			t.Fatalf("chunk %d: n = %d, err = %v", chunk, n, err)
		}
		if !state.Equal(st, ref) {
			t.Fatalf("chunk %d: state differs from a single-chunk replay", chunk)
		}
	}
}

func TestFailedPriorVoidLookupDoesNotApplyCommittedBatch(t *testing.T) {
	lookupErr := errors.New("prior void lookup failed")
	log := &fakeLog{priorVoidErr: lookupErr, streamErr: errors.New("blocked replay")}
	st := state.New()
	w := startWriterWithState(t, log, st, Config{})
	ctx := t.Context()
	events := append([]state.Event{{EventID: "login", PlayerID: "p1", Type: state.EventLogin, OccurredAt: 1}}, bets("bet")...)
	if _, err := w.Submit(ctx, events, 1); !errors.Is(err, lookupErr) {
		t.Fatalf("submit error = %v, want %v", err, lookupErr)
	}
	if players, _, _ := st.Counts(); players != 0 {
		t.Fatalf("applied %d players despite the failed pre-apply lookup", players)
	}
}

// A void whose bet lookup keeps failing must not be applied as unmatched:
// the flush fails and the catch-up applies the committed rows later, so live
// state stays equal to a replay.
func TestFailedBetLookupIsLeftToCatchUp(t *testing.T) {
	log := &fakeLog{lookupErr: errors.New("db down"), streamErr: errors.New("blocked replay")}
	st := state.New()
	w := startWriterWithState(t, log, st, Config{})
	ctx := context.Background()
	void := []state.Event{{EventID: "v1", PlayerID: "p1", Type: state.EventBetVoided,
		OccurredAt: 1, VoidedEventID: "b1"}}
	if _, err := w.Submit(ctx, void, 1); err == nil {
		t.Fatal("want the lookup error")
	}
	if seq := st.Watermark().Seq; seq != 0 || st.Pending.Len() != 0 {
		t.Fatalf("watermark = %d, pending = %d; want nothing applied", seq, st.Pending.Len())
	}

	log.mu.Lock()
	log.lookupErr = nil
	log.streamErr = nil
	log.mu.Unlock()
	waitReady(t, w)
	if _, err := w.Submit(ctx, bets("b2"), 1); err != nil {
		t.Fatal(err)
	}
	if seq := st.Watermark().Seq; seq != 2 || st.Pending.Len() != 1 {
		t.Fatalf("watermark = %d, pending = %d; want 2 and 1", seq, st.Pending.Len())
	}
}

func waitReady(t *testing.T, w *Writer) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !w.Ready() {
		if time.Now().After(deadline) {
			t.Fatal("writer did not recover")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestAutonomousRecoveryRetriesFailure(t *testing.T) {
	log := &fakeLog{err: errors.New("ambiguous"), commitOnErr: true, streamErr: errors.New("offline"), streamCalled: make(chan struct{}, 10)}
	st := state.New()
	w := startWriterWithState(t, log, st, Config{})
	if _, err := w.Submit(context.Background(), bets("a"), 1); err == nil {
		t.Fatal("expected insert failure")
	}
	select {
	case <-log.streamCalled:
	case <-time.After(3 * time.Second):
		t.Fatal("no autonomous retry")
	}
	if w.Ready() {
		t.Fatal("ready after failed catch-up")
	}
	if _, err := w.Submit(context.Background(), bets("b"), 1); !errors.Is(err, ErrNotReady) {
		t.Fatalf("submit: %v", err)
	}
	log.mu.Lock()
	log.streamErr = nil
	log.err = nil
	log.mu.Unlock()
	waitReady(t, w)
	if st.Watermark().Seq != 1 {
		t.Fatalf("watermark = %v", st.Watermark())
	}
}

func TestProjectionGateDrainsAdmittedReadersBeforeInsert(t *testing.T) {
	log := &fakeLog{insertStarted: make(chan struct{}, 1)}
	w := startWriter(t, log, Config{FlushEvents: 1})
	if !w.AcquireRead(context.Background()) {
		t.Fatal("reader not admitted")
	}
	done := make(chan error, 1)
	go func() { _, err := w.Submit(context.Background(), bets("a"), 1); done <- err }()
	select {
	case <-log.insertStarted:
		w.ReleaseRead()
		t.Fatal("insert before reader drained")
	case <-time.After(50 * time.Millisecond):
	}
	w.ReleaseRead()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestHealthyFlushAdmitsIngestAndBlocksReads(t *testing.T) {
	log := &fakeLog{block: make(chan struct{}), insertStarted: make(chan struct{}, 2)}
	w := startWriter(t, log, Config{FlushEvents: 1})
	first := make(chan error, 1)
	go func() { _, err := w.Submit(context.Background(), bets("a"), 1); first <- err }()
	<-log.insertStarted
	if !w.Ready() {
		close(log.block)
		t.Fatal("healthy insert made writer unready")
	}
	read := make(chan bool, 1)
	go func() {
		ok := w.AcquireRead(context.Background())
		if ok {
			w.ReleaseRead()
		}
		read <- ok
	}()
	second := make(chan error, 1)
	go func() { _, err := w.Submit(context.Background(), bets("b"), 1); second <- err }()
	deadline := time.Now().Add(time.Second)
	for w.QueueDepth() != 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if w.QueueDepth() != 2 {
		close(log.block)
		t.Fatal("second submit not admitted")
	}
	select {
	case <-read:
		close(log.block)
		t.Fatal("reader did not wait for insert")
	default:
	}
	close(log.block)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	if !<-read {
		t.Fatal("reader rejected after success")
	}
}

func TestCloseCancelsBlockedAutonomousRetry(t *testing.T) {
	log := &fakeLog{ids: map[string]bool{}, err: errors.New("ambiguous"), commitOnErr: true, streamBlock: true, streamCalled: make(chan struct{}, 1)}
	w := New(log, state.New(), nil, Config{FlushEvents: 1})
	done := make(chan struct{})
	go func() { w.Run(); close(done) }()
	if _, err := w.Submit(context.Background(), bets("a"), 1); err == nil {
		t.Fatal("expected failure")
	}
	select {
	case <-log.streamCalled:
	case <-time.After(3 * time.Second):
		w.Close()
		t.Fatal("retry did not start")
	}
	w.Close()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("close did not cancel retry")
	}
}

func TestWaitingReaderRejectedAfterInsertFailure(t *testing.T) {
	log := &fakeLog{block: make(chan struct{}), insertStarted: make(chan struct{}, 1), err: errors.New("ambiguous"), commitOnErr: true, streamBlock: true}
	w := startWriter(t, log, Config{FlushEvents: 1})
	result := make(chan error, 1)
	go func() { _, err := w.Submit(context.Background(), bets("a"), 1); result <- err }()
	<-log.insertStarted
	read := make(chan bool, 1)
	go func() {
		ok := w.AcquireRead(context.Background())
		if ok {
			w.ReleaseRead()
		}
		read <- ok
	}()
	close(log.block)
	if err := <-result; err == nil {
		t.Fatal("expected insert failure")
	}
	if <-read {
		t.Fatal("reader admitted after failed insert")
	}
}

func TestFirstLookupFailureTriggersRecovery(t *testing.T) {
	log := &fakeLog{lookupErr: errors.New("lookup failed"), streamBlock: true, streamCalled: make(chan struct{}, 1)}
	w := startWriter(t, log, Config{FlushEvents: 1})
	result := make(chan error, 1)
	go func() {
		_, err := w.Submit(context.Background(), []state.Event{{EventID: "v", PlayerID: "p1", Type: state.EventBetVoided, VoidedEventID: "b", OccurredAt: 1}}, 1)
		result <- err
	}()
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("expected lookup failure")
		}
	case <-time.After(300 * time.Millisecond):
		t.Fatal("lookup failure did not return promptly")
	}
	if w.Ready() {
		t.Fatal("writer ready after failed lookup")
	}
	select {
	case <-log.streamCalled:
	case <-time.After(2 * time.Second):
		t.Fatal("catch-up did not start")
	}
}

func TestReadWaitRespondsToCancellation(t *testing.T) {
	log := &fakeLog{block: make(chan struct{}), insertStarted: make(chan struct{}, 1)}
	w := startWriter(t, log, Config{FlushEvents: 1})
	done := make(chan error, 1)
	go func() { _, err := w.Submit(context.Background(), bets("a"), 1); done <- err }()
	<-log.insertStarted
	ctx, cancel := context.WithCancel(context.Background())
	read := make(chan bool, 1)
	go func() { read <- w.AcquireRead(ctx) }()
	cancel()
	select {
	case ok := <-read:
		if ok {
			w.ReleaseRead()
			close(log.block)
			t.Fatal("admitted canceled read")
		}
	case <-time.After(time.Second):
		close(log.block)
		t.Fatal("read ignored cancellation")
	}
	close(log.block)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestStopRecoveryUnblocksSnapshotPauseWithoutClosingQueue(t *testing.T) {
	log := &fakeLog{err: errors.New("ambiguous"), commitOnErr: true, streamBlock: true, streamCalled: make(chan struct{}, 1)}
	w := startWriter(t, log, Config{FlushEvents: 1})
	if _, err := w.Submit(context.Background(), bets("a"), 1); err == nil {
		t.Fatal("expected failure")
	}
	select {
	case <-log.streamCalled:
	case <-time.After(2 * time.Second):
		t.Fatal("retry did not start")
	}
	paused := make(chan error, 1)
	go func() {
		paused <- w.Pause(func() error { t.Error("snapshot ran against unavailable projection"); return nil })
	}()
	w.StopRecovery()
	select {
	case err := <-paused:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("pause: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("snapshot pause blocked")
	}
	if w.Ready() {
		t.Fatal("failed projection became ready")
	}
}
