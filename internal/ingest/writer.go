// Package ingest is the bounded ingest queue and the single group-commit
// writer that persists events and applies the new ones to memory.
package ingest

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/devastion/anti-fraud-go/internal/metrics"
	"github.com/devastion/anti-fraud-go/internal/state"
)

// Defaults from SPEC §3.
const (
	DefaultQueueCapacity = 50_000 // events
	DefaultFlushEvents   = 2_000
	DefaultFlushInterval = 5 * time.Millisecond
)

const (
	dbTimeout      = 10 * time.Second
	catchUpTimeout = 5 * time.Minute
)

// Errors returned by Submit.
var (
	ErrOverloaded = errors.New("ingest: queue is full")
	ErrClosed     = errors.New("ingest: writer is closed")
	ErrNotReady   = errors.New("ingest: projection unavailable")
)

// Log is the durable event log the writer flushes to.
type Log interface {
	InsertEvents(ctx context.Context, events []state.Event) ([]state.Inserted, error)
	ReplayLog
}

// Result is the outcome of one submitted request.
type Result struct {
	Accepted   int
	Duplicates int
}

type request struct {
	events []state.Event
	now    int64
	done   chan response
}

type response struct {
	res Result
	err error
}

// Config tunes the writer. Zero fields take the defaults.
type Config struct {
	QueueCapacity int
	FlushEvents   int
	FlushInterval time.Duration
}

// Writer batches submitted events into one INSERT per flush. Run must be
// running for Submit to complete.
type Writer struct {
	log     Log
	st      *state.State
	metrics *metrics.Metrics
	cfg     Config

	mu     sync.RWMutex // guards closed and sends on ch
	closed bool
	ch     chan *request
	queued atomic.Int64 // events submitted and not yet acknowledged

	ctrl    chan pauseRequest
	stopped chan struct{} // closed when Run returns

	// needCatchUp is set when an insert failed: it may have committed anyway,
	// so the log can hold events that are not in memory. Writer goroutine only.
	needCatchUp bool
	gateMu      sync.Mutex
	gateChanged chan struct{}
	gateReaders int
	gateWriting bool
	unavailable atomic.Bool
	retryCtx    context.Context
	retryCancel context.CancelFunc
}

type pauseRequest struct {
	fn   func() error
	done chan error
}

// New returns a writer. m may be nil.
func New(log Log, st *state.State, m *metrics.Metrics, cfg Config) *Writer {
	if cfg.QueueCapacity <= 0 {
		cfg.QueueCapacity = DefaultQueueCapacity
	}
	if cfg.FlushEvents <= 0 {
		cfg.FlushEvents = DefaultFlushEvents
	}
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = DefaultFlushInterval
	}
	if m == nil {
		m = &metrics.Metrics{}
	}
	retryCtx, retryCancel := context.WithCancel(context.Background())
	w := &Writer{
		retryCtx:    retryCtx,
		retryCancel: retryCancel,
		gateChanged: make(chan struct{}),
		log:         log,
		st:          st,
		metrics:     m,
		cfg:         cfg,
		// Every request holds at least one event, so a channel with one slot
		// per event of capacity never blocks a sender admitted by queued.
		ch:      make(chan *request, cfg.QueueCapacity),
		ctrl:    make(chan pauseRequest),
		stopped: make(chan struct{}),
	}
	return w
}

// QueueDepth returns the number of events submitted but not yet acknowledged.
func (w *Writer) QueueDepth() int64 { return w.queued.Load() }

// Ready reports whether the in-memory projection is available.
func (w *Writer) Ready() bool { return !w.unavailable.Load() }

// AcquireRead admits a decision only while the projection is consistent.
// A successful admission must be paired with ReleaseRead.
func (w *Writer) AcquireRead(ctx context.Context) bool {
	for {
		w.gateMu.Lock()
		if w.unavailable.Load() || ctx.Err() != nil {
			w.gateMu.Unlock()
			return false
		}
		if !w.gateWriting {
			w.gateReaders++
			w.gateMu.Unlock()
			return true
		}
		changed := w.gateChanged
		w.gateMu.Unlock()
		select {
		case <-ctx.Done():
			return false
		case <-changed:
		}
	}
}

func (w *Writer) notifyGate() { close(w.gateChanged); w.gateChanged = make(chan struct{}) }
func (w *Writer) ReleaseRead() {
	w.gateMu.Lock()
	w.gateReaders--
	if w.gateReaders == 0 {
		w.notifyGate()
	}
	w.gateMu.Unlock()
}
func (w *Writer) lockProjection() {
	w.gateMu.Lock()
	w.gateWriting = true
	for w.gateReaders != 0 {
		changed := w.gateChanged
		w.gateMu.Unlock()
		<-changed
		w.gateMu.Lock()
	}
	w.gateMu.Unlock()
}
func (w *Writer) unlockProjection() {
	w.gateMu.Lock()
	w.gateWriting = false
	w.notifyGate()
	w.gateMu.Unlock()
}

// StopRecovery cancels active and future writer-loop catch-up without closing the queue.
func (w *Writer) StopRecovery() { w.retryCancel() }

// Submit queues events, received at now (unix ms), and waits until the new
// ones are persisted and applied. It returns ErrOverloaded without queueing
// when the queue is full. If ctx ends first, the events are still processed.
func (w *Writer) Submit(ctx context.Context, events []state.Event, now int64) (Result, error) {
	n := int64(len(events))
	if w.queued.Add(n) > int64(w.cfg.QueueCapacity) {
		w.queued.Add(-n)
		return Result{}, ErrOverloaded
	}
	if !w.Ready() {
		w.queued.Add(-n)
		return Result{}, ErrNotReady
	}
	req := &request{events: events, now: now, done: make(chan response, 1)}
	w.mu.RLock()
	if w.closed {
		w.mu.RUnlock()
		w.queued.Add(-n)
		return Result{}, ErrClosed
	}
	w.ch <- req
	w.mu.RUnlock()

	select {
	case r := <-req.done:
		return r.res, r.err
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}
}

// Close stops accepting events. Run returns once the queue is drained.
func (w *Writer) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.closed {
		w.closed = true
		w.StopRecovery()
		close(w.ch)
	}
}

// Run is the writer loop. It flushes every FlushInterval after the first
// queued request, or as soon as FlushEvents events are queued, and returns
// after Close once every queued request has been flushed. Between flushes it
// runs the functions passed to Pause. Run must be called exactly once.
func (w *Writer) Run() {
	defer close(w.stopped)
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	var batch []*request
	retry := time.NewTimer(time.Hour)
	if !retry.Stop() {
		<-retry.C
	}
	defer retry.Stop()
	var retryC <-chan time.Time
	backoff := 100 * time.Millisecond
	for {
		var first *request
		select {
		case r, ok := <-w.ch:
			if !ok {
				return
			}
			first = r
		case p := <-w.ctrl:
			p.done <- w.paused(w.retryCtx, p.fn)
			continue
		case <-retryC:
			if err := w.catchUp(w.retryCtx); err != nil {
				retry.Reset(backoff)
				retryC = retry.C
				backoff = min(backoff*2, time.Second)
			} else {
				retryC = nil
				backoff = 100 * time.Millisecond
			}
			continue
		}
		batch = append(batch[:0], first)
		n := len(first.events)
		timer.Reset(w.cfg.FlushInterval)
	collect:
		for n < w.cfg.FlushEvents {
			select {
			case r, ok := <-w.ch:
				if !ok {
					break collect
				}
				batch = append(batch, r)
				n += len(r.events)
			case <-timer.C:
				break collect
			}
		}
		timer.Stop()
		w.flush(batch, n)
		if w.needCatchUp && retryC == nil {
			retry.Reset(backoff)
			retryC = retry.C
		}
		clear(batch)
	}
}

func (w *Writer) flush(batch []*request, n int) {
	start := time.Now()
	defer w.queued.Add(-int64(n))

	fail := func(err error) {
		for _, r := range batch {
			r.done <- response{err: err}
		}
	}
	// Memory must hold every logged event before newer ones are applied.
	if err := w.catchUp(w.retryCtx); err != nil {
		fail(err)
		return
	}
	events := make([]state.Event, 0, n)
	for _, r := range batch {
		events = append(events, r.events...)
	}
	w.lockProjection()
	defer w.unlockProjection()
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	inserted, err := w.log.InsertEvents(ctx, events)
	cancel()
	if err != nil {
		slog.Error("flush failed", "events", n, "err", err)
		w.unavailable.Store(true)
		w.needCatchUp = true
		fail(err)
		return
	}

	seqs := make(map[int]int64, len(inserted))
	for _, in := range inserted {
		seqs[in.Index] = in.Seq
	}
	rows := make([]state.Row, 0, len(inserted))
	results := make([]Result, len(batch))
	index := 0
	for bi, r := range batch {
		for i := range r.events {
			if seq, ok := seqs[index]; ok {
				rows = append(rows, state.Row{Seq: seq, Event: &r.events[i], Now: r.now})
				results[bi].Accepted++
			} else {
				results[bi].Duplicates++
			}
			index++
		}
	}
	slices.SortFunc(rows, func(a, b state.Row) int { return cmp.Compare(a.Seq, b.Seq) })

	// All post-commit preflight lookups share a single deadline.
	ctx, cancel = context.WithTimeout(context.Background(), dbTimeout)
	late, err := w.st.Apply(ctx, rows, w.log)
	cancel()
	if err != nil {
		// The rows are committed but not applied. Applying them with
		// unresolved voids would make live state differ from a replay, so
		// leave them to the catch-up that precedes the next flush.
		slog.Error("projection lookup failed, flush left to catch-up", "err", err)
		w.unavailable.Store(true)
		w.needCatchUp = true
		fail(err)
		return
	}

	w.unavailable.Store(false)
	w.metrics.EventsAccepted.Add(int64(len(rows)))
	w.metrics.Duplicates.Add(int64(n - len(rows)))
	w.metrics.LateEvents.Add(int64(late))
	w.metrics.ObserveFlush(time.Since(start))
	for bi, r := range batch {
		r.done <- response{res: results[bi]}
	}
}

// catchUp replays logged events that are not in memory after a failed insert.
// The rows of a failed insert are never applied by the flush itself, so this
// is the only way they reach memory before a restart.
func (w *Writer) catchUp(parent context.Context) error {
	if !w.needCatchUp {
		return nil
	}
	if err := parent.Err(); err != nil {
		return err
	}
	w.lockProjection()
	defer w.unlockProjection()
	ctx, cancel := context.WithTimeout(parent, catchUpTimeout)
	defer cancel()
	n, err := Replay(ctx, w.log, w.st, 0)
	w.metrics.EventsAccepted.Add(n)
	if err != nil {
		slog.Error("catch-up after failed flush", "applied", n, "err", err)
		return err
	}
	if n > 0 {
		slog.Warn("caught up events committed by a failed flush", "events", n)
	}
	w.needCatchUp = false
	w.unavailable.Store(false)
	return nil
}

// paused runs fn in the writer goroutine, after catching up with the log.
func (w *Writer) paused(ctx context.Context, fn func() error) error {
	if err := w.catchUp(ctx); err != nil {
		return err
	}
	return fn()
}

// Pause runs fn while no events are applied: in the writer goroutine between
// two flushes, or directly once Run has returned. Requests keep queueing
// meanwhile. Run must have been started.
func (w *Writer) Pause(fn func() error) error {
	p := pauseRequest{fn: fn, done: make(chan error, 1)}
	select {
	case w.ctrl <- p:
		return <-p.done
	case <-w.stopped:
		return w.paused(w.retryCtx, fn)
	}
}
