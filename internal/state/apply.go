package state

import (
	"container/heap"
	"context"
	"maps"
)

// LateThresholdMs is how far behind now an event may occur before it counts
// as late. Late events are still applied, best-effort.
const LateThresholdMs = 5 * 60 * 1000

// MaxFutureMs is how far ahead of the server clock an accepted event may
// occur. It must equal api.MaxFutureSkew: the pruning clock relies on it.
const MaxFutureMs = 5 * 60 * 1000

// Row is a persisted event to apply.
type Row struct {
	Seq   int64
	Event *Event
	// Now is the server time (unix ms) the event was received at, used only to
	// count late events. It is 0 for replayed events, which are never counted.
	Now int64
}

// BetRef describes a bet referenced by a BET_VOIDED event.
type BetRef struct {
	PlayerID  string
	T         int64
	AmountEUR int64
	// Seq is the bet's seq, or 0 when the bet was found in memory (it was
	// applied before the batch). A void applied before its bet's seq treats
	// the bet as not yet arrived.
	Seq int64
}

// Watermark identifies the last applied event. Seq is 0 when nothing has
// been applied. OccurredAt tells a reseeded log apart from the original even
// when it reuses the same seqs and eventIds.
type Watermark struct {
	Seq        int64
	EventID    string
	OccurredAt int64 // unix ms
}

// Watermark returns the last applied event.
func (s *State) Watermark() Watermark { return s.mark }

// pruneNow is the reference time for pruning per-entity slices and pending
// voids: the latest applied occurredAt minus MaxFutureMs. Every accepted event
// occurred at most MaxFutureMs after it was received. This bound can still
// pass the receipt time of a slower concurrent request; R2 reconstructs any
// late deposit's missing interval. The clock follows log sequence on replay.
func (s *State) pruneNow() int64 { return s.clock - MaxFutureMs }

func turnoverFrontier(clock int64) int64 { return clock - MaxFutureMs - LateThresholdMs }

// WithdrawalTimeExact reports whether the request time is at or after the
// projection's earliest exact R2 time. With no events there is no cutoff.
func (s *State) WithdrawalTimeExact(now int64) bool { return now >= s.exactFrom.Load() }

func (s *State) publishWithdrawalFrontier() {
	if s.mark.Seq != 0 {
		s.exactFrom.Store(turnoverFrontier(s.clock))
	}
}

// pendingBucket is the second, by pruneNow, in which pending voids were last
// pruned. They are pruned whenever pruneNow enters a new second.
func pendingBucket(clock int64) int64 { return max(0, (clock-MaxFutureMs)/1000) }

// BetKey identifies a newly persisted bet for an owner-void lookup.
type BetKey struct {
	EventID, PlayerID string
	Seq               int64
}

// TurnoverRange identifies the compacted bets needed to rebuild a late
// deposit, strictly before its sequence and the event-time frontier.
type TurnoverRange struct {
	PlayerID                string
	From, Before, BeforeSeq int64
}

// TurnoverBet is a historical bet and its owner void, if that void was
// already observed at the requested sequence.
type TurnoverBet struct {
	T, AmountEUR, VoidT int64
	Voided              bool
}

// EventLookup resolves bet/void pairs using the durable log.
type EventLookup interface {
	LookupBets(ctx context.Context, ids []string) (map[string]BetRef, error)
	// LookupPriorVoids returns the occurrence time, keyed by bet ID, of any
	// owner void with a strictly lower sequence than its bet.
	LookupPriorVoids(ctx context.Context, bets []BetKey) (map[string]int64, error)
	// StreamTurnoverBets visits bets in (occurrence, sequence) order.
	StreamTurnoverBets(ctx context.Context, bounds TurnoverRange, visit func(TurnoverBet)) error
}

// prepareVoids resolves the bets referenced by the voids in rows, which must
// be sorted by seq, from the batch itself and from memory. It returns the
// resolved bets and the IDs of the bets that must be looked up in the durable
// log.
func (s *State) prepareVoids(rows []Row) (refs map[string]BetRef, missing []string) {
	for i := range rows {
		if rows[i].Event.Type != EventBetVoided {
			continue
		}
		if refs == nil {
			refs = s.batchBets(rows)
		}
		ev := rows[i].Event
		if _, ok := refs[ev.VoidedEventID]; ok {
			continue
		}
		if b, ok := s.findBet(ev.PlayerID, ev.VoidedEventID); ok {
			refs[ev.VoidedEventID] = BetRef{PlayerID: ev.PlayerID, T: b.T, AmountEUR: b.AmountEUR}
			continue
		}
		missing = append(missing, ev.VoidedEventID)
	}
	return refs, missing
}

func (s *State) batchBets(rows []Row) map[string]BetRef {
	refs := make(map[string]BetRef)
	for _, r := range rows {
		if ev := r.Event; ev.Type == EventBet {
			refs[ev.EventID] = BetRef{PlayerID: ev.PlayerID, T: ev.OccurredAt, AmountEUR: ev.AmountEURE4, Seq: r.Seq}
		}
	}
	return refs
}

func (s *State) findBet(playerID, betID string) (Bet, bool) {
	sh, _ := s.players.shardFor(playerID)
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	if p := sh.find(playerID); p != nil {
		if b := p.findBet(betID); b != nil {
			return *b, true
		}
	}
	return Bet{}, false
}

// A depositForecast simulates only the deposit winner, not the turnover.
// rebuild identifies the last late reset not superseded at the batch cut.
type depositForecast struct {
	settled deposit
	tail    depositTail
	rebuild TurnoverRange
}

func (f *depositForecast) settle(d deposit) bool {
	if !d.after(f.settled) {
		return false
	}
	reset := f.settled.seq == 0 || f.settled.t != d.t
	f.settled = d
	if reset {
		f.rebuild = TurnoverRange{}
	}
	return reset
}

// forecastDeposit copies only heap nodes that can settle by the last touch
// of this player in the batch. An immature root prunes its entire subtree.
func (s *State) forecastDeposit(playerID string, frontier int64) *depositForecast {
	sh, _ := s.players.shardFor(playerID)
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	f := new(depositForecast)
	if p := sh.find(playerID); p != nil {
		f.settled = p.settledDeposit
		f.tail.items = appendSettlingDeposits(f.tail.items, p.deposits.items, 0, frontier)
		heap.Init(&f.tail)
		f.tail.indexTimes()
	}
	return f
}

func appendSettlingDeposits(dst, src []deposit, i int, frontier int64) []deposit {
	if i >= len(src) || src[i].t >= frontier {
		return dst
	}
	dst = append(dst, src[i])
	dst = appendSettlingDeposits(dst, src, 2*i+1, frontier)
	return appendSettlingDeposits(dst, src, 2*i+2, frontier)
}

// walkFrontiers uses the same sequence clock as Apply, without mutating state.
func (s *State) walkFrontiers(rows []Row, visit func(Row, int64)) {
	clock := s.clock
	for i, r := range rows {
		if i == 0 && s.mark.Seq == 0 {
			clock = r.Event.OccurredAt
		} else {
			clock = max(clock, r.Event.OccurredAt)
		}
		visit(r, turnoverFrontier(clock))
	}
}

// rebuildLateDeposits plans at most one historical scan per affected player.
// For an earlier late reset that is superseded within the batch, the winner
// either rebuilds from the log or was retained in the tail beyond that reset's
// temporary floor. The writer gate hides intermediate states during apply.
func (s *State) rebuildLateDeposits(ctx context.Context, rows []Row, lookup EventLookup) (map[int64]rebuiltTurnover, error) {
	if lookup == nil {
		return nil, nil
	}
	var ends map[string]int64
	s.walkFrontiers(rows, func(r Row, frontier int64) {
		ev := r.Event
		if ev.Type == EventDepositApproved && ev.OccurredAt < frontier {
			if ends == nil {
				ends = make(map[string]int64)
			}
			ends[ev.PlayerID] = frontier
		} else if _, ok := ends[ev.PlayerID]; ok {
			ends[ev.PlayerID] = frontier
		}
	})
	if len(ends) == 0 {
		return nil, nil
	}
	forecasts := make(map[string]*depositForecast, len(ends))
	// Use first-touch order for deterministic lookup order, independent of maps.
	ordered := make([]*depositForecast, 0, len(ends))
	s.walkFrontiers(rows, func(r Row, frontier int64) {
		ev := r.Event
		end, ok := ends[ev.PlayerID]
		if !ok {
			return
		}
		f := forecasts[ev.PlayerID]
		if f == nil {
			f = s.forecastDeposit(ev.PlayerID, end)
			forecasts[ev.PlayerID] = f
			ordered = append(ordered, f)
		}
		for f.tail.Len() > 0 && f.tail.items[0].t < frontier {
			f.settle(heap.Pop(&f.tail).(deposit))
		}
		if ev.Type != EventDepositApproved || ev.OccurredAt >= end {
			return
		}
		d := deposit{t: ev.OccurredAt, seq: r.Seq, amount: ev.AmountEURE4}
		if d.t >= frontier {
			f.tail.put(d)
		} else if f.settle(d) {
			f.rebuild = TurnoverRange{PlayerID: ev.PlayerID, From: d.t, Before: frontier, BeforeSeq: r.Seq}
		}
	})
	var rebuilt map[int64]rebuiltTurnover
	for _, f := range ordered {
		bounds := f.rebuild
		if bounds.BeforeSeq == 0 {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var history rebuiltTurnover
		if err := lookup.StreamTurnoverBets(ctx, bounds, func(b TurnoverBet) {
			if !b.Voided || b.VoidT >= bounds.Before {
				history.sum.add(b.AmountEUR)
				if b.Voided {
					history.debits = append(history.debits, voidDebit{betT: b.T, voidT: b.VoidT, amount: b.AmountEUR})
				}
			}
		}); err != nil {
			return nil, err
		}
		if rebuilt == nil {
			rebuilt = make(map[int64]rebuiltTurnover)
		}
		rebuilt[bounds.BeforeSeq] = history
	}
	return rebuilt, nil
}

// Apply applies rows, sorted by seq and newer than the watermark, to the
// state. Bets referenced by voids are found in the batch, in memory, or
// through lookup. Prior voids are also looked up for arriving bets so an
// expired pending candidate still applies. A late deposit can rebuild its
// compacted bet history. A nil lookup skips the log. If a lookup fails,
// nothing is applied, so a retry or replay sees the same state. It returns the number of late events. Only
// the writer goroutine may call it.
func (s *State) Apply(ctx context.Context, rows []Row, lookup EventLookup) (late int, err error) {
	refs, missing := s.prepareVoids(rows)
	if len(missing) > 0 && lookup != nil {
		found, err := lookup.LookupBets(ctx, missing)
		if err != nil {
			return 0, err
		}
		maps.Copy(refs, found)
	}
	var priorVoids map[string]int64
	if lookup != nil {
		var bets []BetKey
		for _, r := range rows {
			if ev := r.Event; ev.Type == EventBet {
				bets = append(bets, BetKey{EventID: ev.EventID, PlayerID: ev.PlayerID, Seq: r.Seq})
			}
		}
		if len(bets) != 0 {
			priorVoids, err = lookup.LookupPriorVoids(ctx, bets)
			if err != nil {
				return 0, err
			}
		}
	}
	rebuilt, err := s.rebuildLateDeposits(ctx, rows, lookup)
	if err != nil {
		return 0, err
	}
	for i := range rows {
		r := &rows[i]
		if r.Now-r.Event.OccurredAt > LateThresholdMs {
			late++
		}
		if s.mark.Seq == 0 {
			s.clock = r.Event.OccurredAt
		} else {
			s.clock = max(s.clock, r.Event.OccurredAt)
		}
		s.apply(r, refs, priorVoids, rebuilt, s.pruneNow())
		s.mark = Watermark{Seq: r.Seq, EventID: r.Event.EventID, OccurredAt: r.Event.OccurredAt}
		if b := pendingBucket(s.clock); b > s.prunedBucket {
			s.Pending.Prune(s.pruneNow())
			s.prunedBucket = b
		}
	}
	s.publishWithdrawalFrontier()
	return late, nil
}

// apply applies one event. now is the pruning reference time (see pruneNow).
func (s *State) apply(r *Row, refs map[string]BetRef, priorVoids map[string]int64, rebuilt map[int64]rebuiltTurnover, now int64) {
	ev, t := r.Event, r.Event.OccurredAt

	ps, psIdx := s.players.shardFor(ev.PlayerID)
	ps.mu.Lock()
	player := ps.intern(ev.PlayerID, psIdx)
	ps.mu.Unlock()

	var h Handles
	if ev.Type == EventDepositApproved || ev.Type == EventDepositDeclined {
		h.Method = s.internMethod(ev.PaymentMethodID)
	}
	if ev.DeviceID != "" {
		ds, dsIdx := s.devices.shardFor(ev.DeviceID)
		ds.mu.Lock()
		h.Device = ds.intern(ev.DeviceID, dsIdx)
		_, pos := splitIndex(h.Device)
		d := ds.at(pos)
		d.SeePlayer(player, t, now)
		if ev.Type == EventDepositDeclined {
			d.AddDecline(t, h.Method, now)
		}
		ds.mu.Unlock()
	}

	ps.mu.Lock()
	defer ps.mu.Unlock()
	_, pos := splitIndex(player)
	p := ps.at(pos)
	if p.Apply(r, h, refs, priorVoids, s.Pending, now) {
		if history, ok := rebuilt[r.Seq]; ok {
			p.turnoverFloor = t
			p.settledTurnover = history.sum
			p.replaceDebits(history.debits)
		}
	}
}

func (s *State) internMethod(id string) uint32 {
	sh, sIdx := s.methods.shardFor(id)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	return sh.intern(id, sIdx)
}
