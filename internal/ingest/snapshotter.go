package ingest

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/devastion/anti-fraud-go/internal/metrics"
	"github.com/devastion/anti-fraud-go/internal/state"
)

// SnapshotInfo describes a snapshot written by Snapshotter.Snapshot.
type SnapshotInfo struct {
	Seq     int64         // watermark
	Bytes   int64         // file size
	Pause   time.Duration // time the writer was paused for
	Elapsed time.Duration // total time, including fsync and rename
	Skipped bool          // nothing was applied since the last snapshot
}

// Snapshotter writes the state to one file, on a schedule or on demand, and
// remembers the watermark of the last snapshot so it can skip unchanged state.
type Snapshotter struct {
	w       *Writer
	st      *state.State
	metrics *metrics.Metrics
	path    string
	// lastSeq is the watermark of the snapshot on disk that matches the log, or
	// -1. It is read in the writer goroutine and written after Commit.
	lastSeq atomic.Int64
}

// NewSnapshotter returns a snapshotter for st, which w applies events to.
// loadedSeq is the watermark of a snapshot that already holds the whole state
// (the one loaded at startup, with nothing replayed after it), or -1 if there
// is none. m may be nil.
func NewSnapshotter(w *Writer, st *state.State, m *metrics.Metrics, path string, loadedSeq int64) *Snapshotter {
	if m == nil {
		m = &metrics.Metrics{}
	}
	s := &Snapshotter{w: w, st: st, metrics: m, path: path}
	s.lastSeq.Store(loadedSeq)
	return s
}

// Snapshot writes the state atomically, as a consistent cut at the current
// watermark. The state is encoded while the writer is paused; fsync and rename
// happen after it resumes. Decisions are not blocked. It does nothing when no
// event was applied since the last snapshot it wrote.
func (s *Snapshotter) Snapshot() (SnapshotInfo, error) {
	start := time.Now()
	var (
		info SnapshotInfo
		sf   *state.SnapshotFile
	)
	err := s.w.Pause(func() error {
		pauseStart := time.Now()
		info.Seq = s.st.Watermark().Seq
		if info.Seq == s.lastSeq.Load() {
			info.Skipped = true
			return nil
		}
		f, err := state.CreateSnapshot(s.path)
		if err != nil {
			return err
		}
		if err := f.Encode(s.st); err != nil {
			f.Abort()
			return err
		}
		sf = f
		info.Pause = time.Since(pauseStart)
		return nil
	})
	if err != nil || info.Skipped {
		return info, err
	}
	info.Bytes = sf.Size()
	if err := sf.Commit(); err != nil {
		return info, err
	}
	s.lastSeq.Store(info.Seq)
	info.Elapsed = time.Since(start)
	return info, nil
}

// Take writes a snapshot and records the outcome in the log and the metrics.
func (s *Snapshotter) Take() {
	info, err := s.Snapshot()
	switch {
	case err != nil:
		s.metrics.SnapshotFailures.Add(1)
		slog.Error("snapshot failed", "path", s.path, "err", err)
	case info.Skipped:
		slog.Debug("snapshot skipped, nothing applied since the last one", "seq", info.Seq)
	default:
		s.metrics.Snapshots.Add(1)
		s.metrics.SnapshotSeq.Store(info.Seq)
		s.metrics.SnapshotBytes.Store(info.Bytes)
		s.metrics.SnapshotPauseMicros.Store(info.Pause.Microseconds())
		slog.Info("snapshot written", "seq", info.Seq, "bytes", info.Bytes, "pause", info.Pause, "elapsed", info.Elapsed)
	}
}

// Loop calls Take every interval until ctx ends.
func (s *Snapshotter) Loop(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.Take()
		}
	}
}
