package api

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devastion/anti-fraud-go/internal/ingest"
	"github.com/devastion/anti-fraud-go/internal/metrics"
	"github.com/devastion/anti-fraud-go/internal/state"
)

func TestMaxFutureSkewMatchesStatePruningClock(t *testing.T) {
	if MaxFutureSkew != state.MaxFutureMs*time.Millisecond {
		t.Fatalf("api.MaxFutureSkew = %v, state.MaxFutureMs = %dms", MaxFutureSkew, state.MaxFutureMs)
	}
}

func TestHealthAndGatingBeforeAndAfterReplay(t *testing.T) {
	m := &metrics.Metrics{}
	m.RegisterRejectCodes(RejectCodes())
	s := &Server{Metrics: m, Now: time.Now}
	h := s.Handler()
	do := func(method, path, body string) (int, string) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		return rec.Code, rec.Body.String()
	}
	check := func(method, path, body string, wantCode int, wantBody string) {
		t.Helper()
		code, got := do(method, path, body)
		if code != wantCode || !strings.Contains(got, wantBody) {
			t.Fatalf("%s %s = %d %s, want %d containing %q", method, path, code, got, wantCode, wantBody)
		}
	}

	// Replay in progress: State and Ingest are not even set yet.
	check("GET", "/health/live", "", http.StatusOK, "ok")
	check("GET", "/health/ready", "", http.StatusServiceUnavailable, "not_ready")
	check("POST", "/decisions", `{"action":"BONUS_CLAIM","playerId":"p1"}`, http.StatusServiceUnavailable, `"NOT_READY"`)
	check("POST", "/events", `{}`, http.StatusServiceUnavailable, `"NOT_READY"`)

	s.State = state.New()
	s.SetReady(true)
	check("GET", "/health/ready", "", http.StatusOK, "ready")
	check("POST", "/decisions", `{"action":"BONUS_CLAIM","playerId":"p1"}`, http.StatusOK, `"ALLOW"`)

	// Shutting down: not ready, but requests on open connections are served.
	s.SetReady(false)
	check("GET", "/health/ready", "", http.StatusServiceUnavailable, "not_ready")
	check("GET", "/health/live", "", http.StatusOK, "ok")
	check("POST", "/decisions", `{"action":"BONUS_CLAIM","playerId":"p1"}`, http.StatusOK, `"ALLOW"`)
}

type testGate struct{ ready bool }

func (g *testGate) Ready() bool                      { return g.ready }
func (g *testGate) AcquireRead(context.Context) bool { return g.ready }
func (g *testGate) ReleaseRead()                     {}

func TestProjectionGate(t *testing.T) {
	m := &metrics.Metrics{}
	m.RegisterRejectCodes(RejectCodes())
	gate := &testGate{ready: true}
	s := &Server{State: state.New(), Metrics: m, Now: time.Now, Projection: gate}
	s.SetReady(true)
	h := s.Handler()
	check := func(method, path, body string, status int) {
		t.Helper()
		r := httptest.NewRecorder()
		h.ServeHTTP(r, httptest.NewRequest(method, path, strings.NewReader(body)))
		if r.Code != status {
			t.Fatalf("%s: %d, want %d", path, r.Code, status)
		}
	}
	gate.ready = false
	check("GET", "/health/live", "", 200)
	check("GET", "/health/ready", "", 503)
	check("POST", "/events", "{}", 503)
	check("POST", "/decisions", "{}", 503)
	gate.ready = true
	check("GET", "/health/ready", "", 200)
	check("POST", "/decisions", `{"action":"BONUS_CLAIM","playerId":"p1"}`, 200)
}

type blockingInsertLog struct {
	started chan struct{}
	release chan struct{}
	seq     int64
}

func (l *blockingInsertLog) InsertEvents(ctx context.Context, events []state.Event) ([]state.Inserted, error) {
	close(l.started)
	select {
	case <-l.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	inserted := make([]state.Inserted, len(events))
	for i := range events {
		inserted[i] = state.Inserted{Index: i, Seq: max(l.seq, 1) + int64(i)}
	}
	return inserted, nil
}
func (l *blockingInsertLog) StreamEvents(context.Context, int64, func(int64, *state.Event) error) error {
	return nil
}
func (l *blockingInsertLog) LookupBets(context.Context, []string) (map[string]state.BetRef, error) {
	return nil, nil
}

func (*blockingInsertLog) LookupPriorVoids(context.Context, []state.BetKey) (map[string]int64, error) {
	return nil, nil
}

func (*blockingInsertLog) StreamTurnoverBets(context.Context, state.TurnoverRange, func(state.TurnoverBet)) error {
	return nil
}

// readWaitContext signals when AcquireRead waits for a blocked projection.
type readWaitContext struct {
	context.Context
	wait func()
}

func (c readWaitContext) Done() <-chan struct{} {
	c.wait()
	return c.Context.Done()
}

func TestWriterGatePreventsDecisionAgainstStaleFrontier(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fallback ProjectionGate
	}{
		{name: "gate-omitted"},
		{name: "unrelated-fallback", fallback: &testGate{ready: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			log := &blockingInsertLog{started: make(chan struct{}), release: make(chan struct{})}
			st := state.New()
			w := ingest.New(log, st, nil, ingest.Config{FlushEvents: 1})
			done := make(chan struct{})
			go func() { w.Run(); close(done) }()
			defer func() { w.Close(); <-done }()
			var release sync.Once
			unblock := func() { release.Do(func() { close(log.release) }) }
			defer unblock()
			at := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
			clockAdvance := state.Event{EventID: "advance", PlayerID: "other", Type: state.EventWin,
				OccurredAt: at.Add(11 * time.Minute).UnixMilli()}
			submitted := make(chan error, 1)
			go func() {
				_, err := w.Submit(ctx, []state.Event{clockAdvance}, clockAdvance.OccurredAt)
				submitted <- err
			}()
			select {
			case <-log.started:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			m := &metrics.Metrics{}
			m.RegisterRejectCodes(RejectCodes())
			s := &Server{State: st, Ingest: w, Projection: tc.fallback, Metrics: m, Now: func() time.Time { return at }}
			h := s.Handler() // Production also constructs the handler before publishing readiness.
			s.SetReady(true)
			ready := httptest.NewRecorder()
			h.ServeHTTP(ready, httptest.NewRequest("GET", "/health/ready", nil))
			if ready.Code != http.StatusOK {
				t.Fatalf("readiness during healthy flush = %d, want 200", ready.Code)
			}
			waiting, responded := make(chan struct{}), make(chan struct{})
			var signal sync.Once
			req := httptest.NewRequest("POST", "/decisions", strings.NewReader(`{"action":"WITHDRAWAL","playerId":"p","amount":"1.00","currency":"EUR","paymentMethodId":"pm"}`))
			req = req.WithContext(readWaitContext{ctx, func() { signal.Do(func() { close(waiting) }) }})
			rec := httptest.NewRecorder()
			go func() { h.ServeHTTP(rec, req); close(responded) }()
			select {
			case <-waiting:
			case <-responded:
				t.Fatalf("decision bypassed the writer gate: %d %s", rec.Code, rec.Body)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			unblock()
			if err := <-submitted; err != nil {
				t.Fatal(err)
			}
			<-responded
			if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"AS_OF_UNAVAILABLE"`) {
				t.Fatalf("decision after frontier advance = %d %s, want 503 AS_OF_UNAVAILABLE", rec.Code, rec.Body)
			}
		})
	}
}

type canceledSubmitter struct{}

func (canceledSubmitter) Submit(context.Context, []state.Event, int64) (ingest.Result, error) {
	return ingest.Result{}, context.Canceled
}

func TestWriterCancellationIsNotClientCancellation(t *testing.T) {
	m := &metrics.Metrics{}
	m.RegisterRejectCodes(RejectCodes())
	s := &Server{Ingest: canceledSubmitter{}, Metrics: m, Now: func() time.Time { return time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC) }}
	s.SetReady(true)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/events", strings.NewReader(`{"eventId":"e1","playerId":"p1","occurredAt":"2025-06-01T11:59:00Z","type":"PASSWORD_RESET"}`))
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 503 || !strings.Contains(rec.Body.String(), "NOT_READY") {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
}

// onReadGate makes admission observable without relying on scheduling sleeps.
type onReadGate struct {
	ProjectionGate
	onRead func()
}

func (g onReadGate) AcquireRead(ctx context.Context) bool {
	g.onRead()
	return g.ProjectionGate.AcquireRead(ctx)
}

func TestDecisionClockMatchesProjectionReadAdmission(t *testing.T) {
	for _, override := range []bool{false, true} {
		name, want := "default", "HOLD"
		if override {
			name, want = "test-override", "ALLOW"
		}
		t.Run(name, func(t *testing.T) {
			at := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
			st := state.New()
			dep := state.Event{EventID: "dep", PlayerID: "p", Type: state.EventDepositApproved, OccurredAt: at.UnixMilli(), AmountEURE4: 10000, PaymentMethodID: "pm"}
			bet := state.Event{EventID: "bet", PlayerID: "p", Type: state.EventBet, OccurredAt: at.UnixMilli(), AmountEURE4: 10000}
			if _, err := st.Apply(t.Context(), []state.Row{{Seq: 1, Event: &dep}}, nil); err != nil {
				t.Fatal(err)
			}
			log := &blockingInsertLog{started: make(chan struct{}), release: make(chan struct{}), seq: 2}
			w := ingest.New(log, st, nil, ingest.Config{FlushEvents: 1})
			done := make(chan struct{})
			go func() { w.Run(); close(done) }()
			defer func() { w.Close(); <-done }()
			var release sync.Once
			unblock := func() { release.Do(func() { close(log.release) }) }
			defer unblock()
			voidAt := at.Add(time.Millisecond)
			applied := make(chan error, 1)
			go func() {
				void := state.Event{EventID: "void", PlayerID: "p", Type: state.EventBetVoided, VoidedEventID: "bet", OccurredAt: voidAt.UnixMilli()}
				_, err := w.Submit(t.Context(), []state.Event{bet, void}, voidAt.UnixMilli())
				applied <- err
			}()
			<-log.started
			reading := make(chan struct{})
			var clock atomic.Int64
			clock.Store(at.UnixMilli())
			m := &metrics.Metrics{}
			m.RegisterRejectCodes(RejectCodes())
			s := &Server{State: st, Projection: onReadGate{w, func() { close(reading) }}, Metrics: m,
				Now: func() time.Time { return time.UnixMilli(clock.Load()) }, TestMode: override}
			s.SetReady(true)
			req := httptest.NewRequest("POST", "/decisions", strings.NewReader(`{"action":"WITHDRAWAL","playerId":"p","amount":"1.00","currency":"EUR","paymentMethodId":"pm"}`))
			if override {
				req.Header.Set(TestNowHeader, at.Format(time.RFC3339Nano))
			}
			rec := httptest.NewRecorder()
			responded := make(chan struct{})
			go func() { s.Handler().ServeHTTP(rec, req); close(responded) }()
			select {
			case <-reading:
			case <-responded:
				t.Fatalf("decision did not enter gate: %d %s", rec.Code, rec.Body)
			}
			clock.Store(voidAt.UnixMilli())
			unblock()
			if err := <-applied; err != nil {
				t.Fatal(err)
			}
			<-responded
			if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"decision":"`+want+`"`) {
				t.Fatalf("decision = %d %s; want %s", rec.Code, rec.Body, want)
			}
		})
	}
}

func TestWithdrawalRejectsTimesBeforeFrontierAfterSnapshot(t *testing.T) {
	st := state.New()
	edge := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	dep := state.Event{EventID: "d", PlayerID: "p", Type: state.EventDepositApproved,
		OccurredAt: edge.Add(-time.Minute).UnixMilli(), AmountEURE4: 10000, PaymentMethodID: "pm"}
	// The new approval settles at the frontier. Before its occurrence a
	// naive settled read loses the older approval and can falsely ALLOW.
	newDep := dep
	newDep.EventID, newDep.OccurredAt = "new-d", edge.Add(-time.Millisecond).UnixMilli()
	advance := state.Event{EventID: "w", PlayerID: "p", Type: state.EventWin, OccurredAt: edge.Add(10 * time.Minute).UnixMilli()}
	if _, err := st.Apply(t.Context(), []state.Row{{Seq: 1, Event: &dep}, {Seq: 2, Event: &newDep}, {Seq: 3, Event: &advance}}, nil); err != nil {
		t.Fatal(err)
	}
	var data bytes.Buffer
	if err := st.WriteSnapshot(&data); err != nil {
		t.Fatal(err)
	}
	restored, err := state.ReadSnapshot(data.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	const withdrawal = `{"action":"WITHDRAWAL","playerId":"p","amount":"1.00","currency":"EUR","paymentMethodId":"pm"}`
	const bonus = `{"action":"BONUS_CLAIM","playerId":"p"}`
	for _, tc := range []struct {
		name, body, want string
		st               *state.State
		at               time.Time
		override         bool
		status           int
	}{
		{"default-before", withdrawal, `"AS_OF_UNAVAILABLE"`, st, edge.Add(-2 * time.Millisecond), false, 503},
		{"override-before-restored", withdrawal, `"AS_OF_UNAVAILABLE"`, restored, edge.Add(-time.Millisecond), true, 503},
		{"default-at-restored", withdrawal, `"HOLD"`, restored, edge, false, 200},
		{"override-at", withdrawal, `"HOLD"`, st, edge, true, 200},
		{"unrelated-action", bonus, `"ALLOW"`, restored, edge.Add(-time.Millisecond), false, 200},
		{"empty-state", withdrawal, `"REVIEW"`, state.New(), edge.Add(-time.Hour), false, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &metrics.Metrics{}
			m.RegisterRejectCodes(RejectCodes())
			s := &Server{State: tc.st, Projection: &testGate{ready: true}, TestMode: tc.override, Metrics: m,
				Now: func() time.Time {
					if tc.override {
						t.Fatal("explicit override sampled the default clock")
					}
					return tc.at
				}}
			s.SetReady(true)
			req := httptest.NewRequest("POST", "/decisions", strings.NewReader(tc.body))
			if tc.override {
				req.Header.Set(TestNowHeader, tc.at.Format(time.RFC3339Nano))
			}
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)
			if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.want) {
				t.Fatalf("decision = %d %s; want %d containing %s", rec.Code, rec.Body, tc.status, tc.want)
			}
		})
	}
}
