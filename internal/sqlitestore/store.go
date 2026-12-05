// Package sqlitestore implements the SQLite durable event log.
package sqlitestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"

	_ "modernc.org/sqlite"

	"github.com/devastion/anti-fraud-go/internal/money"
	"github.com/devastion/anti-fraud-go/internal/state"
)

type Store struct{ db *sql.DB }
type Inserted = state.Inserted

// Open opens a file-backed log. Pragmas in the DSN apply to every connection.
func Open(ctx context.Context, path string) (*Store, error) {
	if path == "" || path == ":memory:" {
		return nil, errors.New("sqlite: file path required")
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("sqlite path: %w", err)
	}
	u := &url.URL{Scheme: "file", Path: path}
	q := u.Query()
	q.Add("_pragma", "busy_timeout(10000)")
	q.Add("_pragma", "synchronous(FULL)")
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(4)
	fail := func(err error) (*Store, error) { db.Close(); return nil, err }
	var mode string
	if err = db.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&mode); err != nil {
		return fail(fmt.Errorf("sqlite WAL: %w", err))
	}
	if !strings.EqualFold(mode, "wal") {
		return fail(fmt.Errorf("sqlite WAL unavailable: %s", mode))
	}
	schema := `CREATE TABLE IF NOT EXISTS events (seq INTEGER PRIMARY KEY AUTOINCREMENT, event_id TEXT NOT NULL UNIQUE, player_id TEXT NOT NULL, type INTEGER NOT NULL, occurred_at INTEGER NOT NULL, amount_e4 INTEGER, amount_eur_e4 INTEGER, currency TEXT, device_id TEXT, ip TEXT, payment_method_id TEXT, voided_event_id TEXT); CREATE UNIQUE INDEX IF NOT EXISTS events_one_void_per_bet ON events(voided_event_id) WHERE type = ` + strconv.Itoa(int(state.EventBetVoided))
	if _, err = db.ExecContext(ctx, schema); err != nil {
		return fail(fmt.Errorf("sqlite schema: %w", err))
	}
	return &Store{db: db}, nil
}
func (s *Store) Close() error { return s.db.Close() }
func optional(v string) any {
	if v == "" {
		return nil
	}
	return v
}
func (s *Store) InsertEvents(ctx context.Context, events []state.Event) ([]Inserted, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin insert: %w", err)
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO events(event_id,player_id,type,occurred_at,amount_e4,amount_eur_e4,currency,device_id,ip,payment_method_id,voided_event_id) VALUES(?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT DO NOTHING RETURNING seq`)
	if err != nil {
		return nil, fmt.Errorf("prepare insert: %w", err)
	}
	defer stmt.Close()
	out := make([]Inserted, 0, len(events))
	for i := range events {
		e := &events[i]
		var a, ae, c any
		if e.Currency != money.NoCurrency {
			a = e.AmountE4
			ae = e.AmountEURE4
			c = e.Currency.String()
		}
		var seq int64
		err = stmt.QueryRowContext(ctx, e.EventID, e.PlayerID, int(e.Type), e.OccurredAt, a, ae, c, optional(e.DeviceID), optional(e.IP), optional(e.PaymentMethodID), optional(e.VoidedEventID)).Scan(&seq)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("insert event %d: %w", i, err)
		}
		out = append(out, Inserted{Seq: seq, EventID: e.EventID, Index: i})
	}
	if err = tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit insert: %w", err)
	}
	return out, nil
}
func (s *Store) LookupBets(ctx context.Context, ids []string) (map[string]state.BetRef, error) {
	out := make(map[string]state.BetRef, len(ids))
	for start := 0; start < len(ids); start += 400 {
		end := min(start+400, len(ids))
		args := make([]any, 0, end-start+1)
		args = append(args, int(state.EventBet))
		for _, id := range ids[start:end] {
			args = append(args, id)
		}
		query := `SELECT seq,event_id,player_id,occurred_at,amount_eur_e4 FROM events WHERE type=? AND event_id IN (` + strings.TrimRight(strings.Repeat("?,", end-start), ",") + ")"
		rows, err := s.db.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, fmt.Errorf("lookup bets: %w", err)
		}
		for rows.Next() {
			var id string
			var r state.BetRef
			if err = rows.Scan(&r.Seq, &id, &r.PlayerID, &r.T, &r.AmountEUR); err != nil {
				rows.Close()
				return nil, err
			}
			out[id] = r
		}
		err = rows.Err()
		closeErr := rows.Close()
		if err != nil {
			return nil, err
		}
		if closeErr != nil {
			return nil, closeErr
		}
	}
	return out, nil
}
func (s *Store) StreamEvents(ctx context.Context, after int64, fn func(int64, *state.Event) error) error {
	rows, err := s.db.QueryContext(ctx, `SELECT seq,event_id,player_id,type,occurred_at,amount_e4,amount_eur_e4,currency,device_id,ip,payment_method_id,voided_event_id FROM events WHERE seq>? ORDER BY seq`, after)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var seq int64
		var e state.Event
		var typ int
		var a, ae sql.NullInt64
		var c, d, ip, pm, v sql.NullString
		if err = rows.Scan(&seq, &e.EventID, &e.PlayerID, &typ, &e.OccurredAt, &a, &ae, &c, &d, &ip, &pm, &v); err != nil {
			return err
		}
		e.Type = state.EventType(typ)
		if c.Valid {
			cur, ok := money.ParseCurrency(c.String)
			if !ok || !a.Valid || !ae.Valid {
				return fmt.Errorf("invalid currency or amount at seq %d", seq)
			}
			e.Currency = cur
			e.AmountE4 = a.Int64
			e.AmountEURE4 = ae.Int64
		}
		e.DeviceID = d.String
		e.IP = ip.String
		e.PaymentMethodID = pm.String
		e.VoidedEventID = v.String
		if err = fn(seq, &e); err != nil {
			return err
		}
	}
	return rows.Err()
}
func (s *Store) WatermarkAt(ctx context.Context, seq int64) (state.Watermark, bool, error) {
	var m state.Watermark
	err := s.db.QueryRowContext(ctx, `SELECT event_id,occurred_at FROM events WHERE seq=?`, seq).Scan(&m.EventID, &m.OccurredAt)
	if errors.Is(err, sql.ErrNoRows) {
		return m, false, nil
	}
	if err != nil {
		return m, false, err
	}
	m.Seq = seq
	return m, true, nil
}
