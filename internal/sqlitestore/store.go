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
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fail(fmt.Errorf("sqlite schema begin: %w", err))
	}
	defer tx.Rollback()
	schema := `CREATE TABLE IF NOT EXISTS events (seq INTEGER PRIMARY KEY AUTOINCREMENT, event_id TEXT NOT NULL UNIQUE, player_id TEXT NOT NULL, type INTEGER NOT NULL, occurred_at INTEGER NOT NULL, amount_e4 INTEGER, amount_eur_e4 INTEGER, currency TEXT, device_id TEXT, ip TEXT, payment_method_id TEXT, voided_event_id TEXT);
	CREATE UNIQUE INDEX IF NOT EXISTS events_one_void_per_player_bet ON events(player_id, voided_event_id) WHERE type = ` + strconv.Itoa(int(state.EventBetVoided)) + `;
	CREATE INDEX IF NOT EXISTS events_turnover_bets ON events(player_id, occurred_at) WHERE type = ` + strconv.Itoa(int(state.EventBet)) + `;
	DROP INDEX IF EXISTS events_one_void_per_bet;`
	if _, err = tx.ExecContext(ctx, schema); err != nil {
		return fail(fmt.Errorf("sqlite schema: %w", err))
	}
	if err = tx.Commit(); err != nil {
		return fail(fmt.Errorf("sqlite schema commit: %w", err))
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

// LookupPriorVoids finds earlier owner voids, including candidates no longer
// pending in memory. The partial (player_id, voided_event_id) index serves
// these point lookups; the literal type predicate matches that index.
func (s *Store) LookupPriorVoids(ctx context.Context, bets []state.BetKey) (map[string]int64, error) {
	const chunkSize = 300 // fewer than 999 bind parameters per query
	var out map[string]int64
	for start := 0; start < len(bets); start += chunkSize {
		end := min(start+chunkSize, len(bets))
		if err := s.lookupPriorVoids(ctx, bets[start:end], &out); err != nil {
			return nil, fmt.Errorf("lookup prior voids: %w", err)
		}
	}
	return out, nil
}

func (s *Store) lookupPriorVoids(ctx context.Context, bets []state.BetKey, out *map[string]int64) error {
	args := make([]any, 0, 3*len(bets))
	for _, bet := range bets {
		args = append(args, bet.PlayerID, bet.EventID, bet.Seq)
	}
	values := strings.TrimSuffix(strings.Repeat("(?,?,?),", len(bets)), ",")
	query := `WITH bets(player_id,bet_id,seq) AS (VALUES ` + values + `)
		SELECT b.bet_id,v.occurred_at FROM bets b CROSS JOIN events v
		WHERE v.player_id=b.player_id AND v.voided_event_id=b.bet_id AND v.seq<b.seq AND v.type=` +
		strconv.Itoa(int(state.EventBetVoided))
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var t int64
		if err := rows.Scan(&id, &t); err != nil {
			return err
		}
		if *out == nil {
			*out = make(map[string]int64)
		}
		(*out)[id] = t
	}
	return rows.Err()
}

// StreamTurnoverBets rebuilds the compacted interval of one late deposit.
// Both bets and owner voids are limited to the prefix before that deposit.
func (s *Store) StreamTurnoverBets(ctx context.Context, r state.TurnoverRange, visit func(state.TurnoverBet)) error {
	query := `SELECT b.occurred_at, b.amount_eur_e4, v.occurred_at
		FROM events b LEFT JOIN events v ON v.player_id=b.player_id AND v.voided_event_id=b.event_id
		AND v.seq<? AND v.type=` + strconv.Itoa(int(state.EventBetVoided)) + `
		WHERE b.player_id=? AND b.occurred_at>=? AND b.occurred_at<? AND b.seq<? AND b.type=` +
		strconv.Itoa(int(state.EventBet)) + ` ORDER BY b.occurred_at,b.seq`
	rows, err := s.db.QueryContext(ctx, query, r.BeforeSeq, r.PlayerID, r.From, r.Before, r.BeforeSeq)
	if err != nil {
		return fmt.Errorf("rebuild compacted turnover: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var bet state.TurnoverBet
		var voidT sql.NullInt64
		if err := rows.Scan(&bet.T, &bet.AmountEUR, &voidT); err != nil {
			return fmt.Errorf("scan compacted bet: %w", err)
		}
		bet.VoidT, bet.Voided = voidT.Int64, voidT.Valid
		visit(bet)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read compacted turnover: %w", err)
	}
	return nil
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
