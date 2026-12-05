package state

import (
	"container/heap"
	"math"
	"math/bits"
	"slices"
)

// Bet is a recent wager whose occurrence and void times can differ.
type Bet struct {
	ID        string
	T         int64
	AmountEUR int64
	voidT     int64
	voided    bool
}

type deposit struct{ t, seq, amount int64 }

func (d deposit) after(other deposit) bool {
	return other.seq == 0 || d.t > other.t || d.t == other.t && d.seq > other.seq
}

// depositTail is a min-heap with one approval per occurrence timestamp.
// A small tail uses a bounded search; larger tails index times to avoid a
// scan on insert or replacement. Replacing a sequence never moves the node.
type depositTail struct {
	items []deposit
	index map[int64]int
}

const depositIndexThreshold = 8

func (h *depositTail) put(d deposit) {
	i, found := h.index[d.t]
	if h.index == nil {
		for j, old := range h.items {
			if old.t == d.t {
				i, found = j, true
				break
			}
		}
	}
	if found {
		if d.seq > h.items[i].seq {
			h.items[i] = d
		}
		return
	}
	heap.Push(h, d)
	if h.index == nil && h.Len() > depositIndexThreshold {
		h.indexTimes()
	}
}

func (h *depositTail) indexTimes() {
	if h.Len() > depositIndexThreshold {
		h.index = make(map[int64]int, h.Len())
		for i, d := range h.items {
			h.index[d.t] = i
		}
	}
}

func (h *depositTail) Len() int           { return len(h.items) }
func (h *depositTail) Less(i, j int) bool { return h.items[i].t < h.items[j].t }
func (h *depositTail) Swap(i, j int) {
	h.items[i], h.items[j] = h.items[j], h.items[i]
	if h.index != nil {
		h.index[h.items[i].t], h.index[h.items[j].t] = i, j
	}
}
func (h *depositTail) Push(value any) {
	d := value.(deposit)
	if h.index != nil {
		h.index[d.t] = h.Len()
	}
	h.items = append(h.items, d)
}
func (h *depositTail) Pop() any {
	last := h.Len() - 1
	d := h.items[last]
	h.items = h.items[:last]
	delete(h.index, d.t)
	// Keep a gap between creating and releasing the index to avoid churn.
	if last <= depositIndexThreshold/2 {
		h.index = nil
	}
	return d
}

// A debit refers to a bet already included in the settled turnover. Keep the
// bet time so a deposit reset can discard the debit along with its credit.
type voidDebit struct{ betT, voidT, amount int64 }

type rebuiltTurnover struct {
	sum    turnover
	debits []voidDebit
}

// There are at most MaxInt64 persisted rows and each amount fits in an int64,
// so two words suffice for exact turnover even before future debits take effect.
type turnover struct{ lo, hi uint64 }

func (v *turnover) add(amount int64) {
	var carry uint64
	v.lo, carry = bits.Add64(v.lo, uint64(amount), 0)
	v.hi += carry
}

func (v *turnover) sub(amount int64) {
	var borrow uint64
	v.lo, borrow = bits.Sub64(v.lo, uint64(amount), 0)
	v.hi -= borrow
}

// TurnoverAt returns the latest approved deposit amount and its non-voided
// turnover as of now, in EUR E4. A zero deposit means no approval. Values
// above MaxInt64 can be capped on return: they cover every possible deposit.
// Callers must reject times before the compaction frontier.
func (p *Player) TurnoverAt(now int64) (depositEUR, turnoverEUR int64) {
	last := p.settledDeposit
	for _, d := range p.deposits.items {
		if d.t <= now && d.after(last) {
			last = d
		}
	}
	if last.seq == 0 || last.t > now {
		return 0, 0
	}
	floor := last.t
	var sum turnover
	if last.t == p.settledDeposit.t && p.settledDeposit.seq != 0 {
		floor, sum = p.turnoverFloor, p.settledTurnover
		for _, d := range p.debits {
			if d.betT >= floor && d.voidT <= now {
				sum.sub(d.amount)
			}
		}
	}
	for _, b := range p.RecentBets {
		if floor <= b.T && b.T <= now && (!b.voided || now < b.voidT) {
			sum.add(b.AmountEUR)
		}
	}
	if sum.hi != 0 || sum.lo > math.MaxInt64 {
		return last.amount, math.MaxInt64
	}
	return last.amount, int64(sum.lo)
}

// compactTurnover settles occurrences strictly below the frontier. Bets on
// the frontier stay in the tail so a deposit arriving at that same instant
// can still count them, independent of sequence order.
func (p *Player) compactTurnover(frontier int64) {
	oldFloor := p.turnoverFloor
	for p.deposits.Len() > 0 && p.deposits.items[0].t < frontier {
		d := heap.Pop(&p.deposits).(deposit)
		p.settleDeposit(d, d.t)
	}
	if len(p.RecentBets) > 0 && p.minBetT < frontier {
		p.minBetT = math.MaxInt64
		p.RecentBets = slices.DeleteFunc(p.RecentBets, func(b Bet) bool {
			if b.T >= frontier {
				p.minBetT = min(p.minBetT, b.T)
				return false
			}
			p.settleBet(b, frontier)
			return true
		})
	}
	if len(p.debits) > 0 && (p.minDebitT < frontier || oldFloor != p.turnoverFloor) {
		p.minDebitT = math.MaxInt64
		p.debits = slices.DeleteFunc(p.debits, func(d voidDebit) bool {
			if d.betT < p.turnoverFloor {
				return true // the deposit reset already removed this credit
			}
			if d.voidT >= frontier {
				p.minDebitT = min(p.minDebitT, d.voidT)
				return false
			}
			p.settledTurnover.sub(d.amount)
			return true
		})
	}
}

func (p *Player) addDebit(d voidDebit) {
	if len(p.debits) == 0 || d.voidT < p.minDebitT {
		p.minDebitT = d.voidT
	}
	p.debits = append(p.debits, d)
}

func (p *Player) replaceDebits(debits []voidDebit) {
	p.debits = debits
	p.minDebitT = math.MaxInt64
	for _, d := range debits {
		p.minDebitT = min(p.minDebitT, d.voidT)
	}
}

func (p *Player) recordDeposit(d deposit, frontier int64) (lateReset bool) {
	if d.t >= frontier {
		p.deposits.put(d)
		return false
	}
	// Without the durable log, compacted history cannot be split. For a late
	// reset use the frontier until State.Apply installs a sequence-bounded
	// rebuild of the missing interval.
	if p.settleDeposit(d, frontier) {
		p.debits = nil // all credits before this floor were reset
		return true
	}
	return false
}

// settleDeposit returns whether it reset turnover (a later sequence at the
// same instant changes the deposit amount, not the set of qualifying bets).
func (p *Player) settleDeposit(d deposit, floor int64) bool {
	if !d.after(p.settledDeposit) {
		return false
	}
	reset := p.settledDeposit.seq == 0 || p.settledDeposit.t != d.t
	p.settledDeposit = d
	if reset {
		p.turnoverFloor, p.settledTurnover = floor, turnover{}
	}
	return reset
}

func (p *Player) recordBet(b Bet, frontier int64) {
	if b.T >= frontier {
		if len(p.RecentBets) == 0 || b.T < p.minBetT {
			p.minBetT = b.T
		}
		p.RecentBets = append(p.RecentBets, b)
		return
	}
	p.settleBet(b, frontier)
}

func (p *Player) settleBet(b Bet, frontier int64) {
	if p.settledDeposit.seq == 0 || b.T < p.turnoverFloor || b.voided && b.voidT < frontier {
		return
	}
	p.settledTurnover.add(b.AmountEUR)
	if b.voided {
		p.addDebit(voidDebit{betT: b.T, voidT: b.voidT, amount: b.AmountEUR})
	}
}

func (p *Player) findBet(id string) *Bet {
	for i := range p.RecentBets {
		if p.RecentBets[i].ID == id {
			return &p.RecentBets[i]
		}
	}
	return nil
}

func (p *Player) applyVoid(r *Row, refs map[string]BetRef, pending *PendingVoids, frontier int64) {
	ev := r.Event
	id, t := ev.VoidedEventID, ev.OccurredAt
	if b := p.findBet(id); b != nil {
		if !b.voided {
			b.voidT, b.voided = t, true
		}
		return
	}
	ref, ok := refs[id]
	switch {
	case !ok || ref.Seq > r.Seq:
		pending.Add(id, ev.PlayerID, t)
	case ref.PlayerID != ev.PlayerID || p.settledDeposit.seq == 0 || ref.T < p.turnoverFloor:
		return
	case t < frontier:
		p.settledTurnover.sub(ref.AmountEUR)
	default:
		p.addDebit(voidDebit{betT: ref.T, voidT: t, amount: ref.AmountEUR})
	}
}

func (d deposit) appendSnapshot(b []byte) []byte {
	b = appendVarint(b, d.t)
	b = appendVarint(b, d.seq)
	return appendVarint(b, d.amount)
}

func readDeposit(d *decoder) deposit {
	return deposit{t: d.varint(), seq: d.varint(), amount: d.varint()}
}

func (p *Player) appendTurnover(b []byte) []byte {
	b = p.settledDeposit.appendSnapshot(b)
	b = appendVarint(b, p.turnoverFloor)
	b = appendUvarint(b, p.settledTurnover.lo)
	b = appendUvarint(b, p.settledTurnover.hi)
	b = appendUvarint(b, uint64(p.deposits.Len()))
	for _, d := range p.deposits.items {
		b = d.appendSnapshot(b)
	}
	b = appendUvarint(b, uint64(len(p.RecentBets)))
	for _, bet := range p.RecentBets {
		b = appendString(b, bet.ID)
		b = appendVarint(b, bet.T)
		b = appendVarint(b, bet.AmountEUR)
		b = appendBool(b, bet.voided)
		if bet.voided {
			b = appendVarint(b, bet.voidT)
		}
	}
	b = appendUvarint(b, uint64(len(p.debits)))
	for _, d := range p.debits {
		b = appendVarint(b, d.betT)
		b = appendVarint(b, d.voidT)
		b = appendVarint(b, d.amount)
	}
	return b
}

func (p *Player) decodeTurnover(d *decoder) {
	p.settledDeposit = readDeposit(d)
	p.turnoverFloor = d.varint()
	p.settledTurnover = turnover{lo: d.uvarint(), hi: d.uvarint()}
	if n := d.count(3); n > 0 {
		p.deposits.items = make([]deposit, n)
		for i := range p.deposits.items {
			p.deposits.items[i] = readDeposit(d)
		}
		p.deposits.indexTimes()
	}
	if n := d.count(4); n > 0 {
		p.RecentBets = make([]Bet, n)
		p.minBetT = math.MaxInt64
		for i := range p.RecentBets {
			bet := Bet{ID: d.string(), T: d.varint(), AmountEUR: d.varint(), voided: d.bool()}
			if bet.voided {
				bet.voidT = d.varint()
			}
			p.RecentBets[i] = bet
			p.minBetT = min(p.minBetT, bet.T)
		}
	}
	if n := d.count(3); n > 0 {
		debits := make([]voidDebit, n)
		for i := range debits {
			debits[i] = voidDebit{betT: d.varint(), voidT: d.varint(), amount: d.varint()}
		}
		p.replaceDebits(debits)
	}
}
