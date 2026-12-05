package state

import (
	"encoding/binary"
	"math"
	"slices"
)

// Retention windows, in milliseconds, for pruned per-entity slices.
const (
	RecentBetsRetentionMs    = 6 * 60 * 1000
	DeclinesRetentionMs      = 15 * 60 * 1000
	DevicePlayersRetentionMs = 30 * 24 * 60 * 60 * 1000
)

// Bet is a recent bet kept for turnover recomputation and void matching.
type Bet struct {
	IDHash    uint64
	T         int64
	AmountEUR int64
	Voided    bool
}

// Decline is a declined deposit.
type Decline struct {
	T  int64
	PM uint32
}

// PlayerDevice records when a player first used a device.
type PlayerDevice struct {
	Device           uint32
	FirstSeenT       int64
	FirstSeenIsLogin bool
}

// Player is the rule state for one player. Timestamps are unix ms; 0 means never.
// The zero value is a player with no history. Events change it only through Apply.
type Player struct {
	LastDepositT   int64
	LastDepositEUR int64
	LastDepositSeq int64 // 0 means no approved deposit
	// TurnoverEUR is the sum of non-voided bets with T >= LastDepositT.
	TurnoverEUR int64

	PasswordReset     MaxTS
	PayoutMethodAdded MaxTS

	RecentBets  []Bet
	Declines    []Decline
	Devices     []PlayerDevice
	ApprovedPMs []uint32 // sorted ascending, unique
}

// Handles are the interned indexes of the device and payment method an event
// refers to. Device is meaningful only when the event has a deviceId, Method
// only for deposit events.
type Handles struct {
	Device, Method uint32
}

// Apply applies one persisted event. refs resolves the bets referenced by
// voids and pending holds voids whose bet has not arrived (see
// State.Apply); now is the pruning reference time. A bet later in the same
// batch, or not found at all, makes a void pending until the bet arrives. A
// bet of another player is ignored.
func (p *Player) Apply(r *Row, h Handles, refs map[string]BetRef, pending *PendingVoids, now int64) {
	ev, t := r.Event, r.Event.OccurredAt
	if ev.DeviceID != "" {
		p.seeDevice(h.Device, t, ev.Type == EventLogin)
	}
	switch ev.Type {
	case EventDepositDeclined:
		p.addDecline(t, h.Method, now)
	case EventDepositApproved:
		p.applyDepositApproved(t, r.Seq, ev.AmountEURE4, h.Method)
	case EventBet:
		p.applyBet(HashID(ev.EventID), t, ev.AmountEURE4, pending.Take(ev.EventID, ev.PlayerID), now)
	case EventBetVoided:
		p.applyVoid(r, refs, pending)
	case EventPasswordReset:
		p.PasswordReset.Observe(t)
	case EventPayoutMethodAdded:
		p.PayoutMethodAdded.Observe(t)
	}
}

// HasDeposit reports whether the player has an approved deposit.
func (p *Player) HasDeposit() bool { return p.LastDepositSeq > 0 }

// HasApprovedPM reports whether pm was used in an approved deposit.
func (p *Player) HasApprovedPM(pm uint32) bool {
	_, ok := slices.BinarySearch(p.ApprovedPMs, pm)
	return ok
}

// seeDevice records any event carrying a deviceId. The earliest sighting wins;
// on a tie, a LOGIN marks the sighting as a login.
func (p *Player) seeDevice(dev uint32, t int64, isLogin bool) {
	for i := range p.Devices {
		d := &p.Devices[i]
		if d.Device != dev {
			continue
		}
		switch {
		case t < d.FirstSeenT:
			d.FirstSeenT, d.FirstSeenIsLogin = t, isLogin
		case t == d.FirstSeenT && isLogin:
			d.FirstSeenIsLogin = true
		}
		return
	}
	p.Devices = append(p.Devices, PlayerDevice{Device: dev, FirstSeenT: t, FirstSeenIsLogin: isLogin})
}

// addDecline records a DEPOSIT_DECLINED, pruning declines older than
// DeclinesRetentionMs relative to now.
func (p *Player) addDecline(t int64, pm uint32, now int64) {
	p.Declines = append(pruneDeclines(p.Declines, now-DeclinesRetentionMs), Decline{T: t, PM: pm})
}

// applyDepositApproved records an approved deposit. If (t, seq) is newer than
// the current last deposit, it becomes the last deposit and turnover is
// recomputed from RecentBets.
func (p *Player) applyDepositApproved(t, seq, amountEUR int64, pm uint32) {
	if i, ok := slices.BinarySearch(p.ApprovedPMs, pm); !ok {
		p.ApprovedPMs = slices.Insert(p.ApprovedPMs, i, pm)
	}
	if p.HasDeposit() && (t < p.LastDepositT || (t == p.LastDepositT && seq <= p.LastDepositSeq)) {
		return
	}
	p.LastDepositT, p.LastDepositEUR, p.LastDepositSeq = t, amountEUR, seq
	var sum int64
	for _, b := range p.RecentBets {
		if !b.Voided && b.T >= t {
			sum = addSat(sum, b.AmountEUR)
		}
	}
	p.TurnoverEUR = sum
}

// applyBet records a BET. voided is true when a void for this bet arrived
// first; such a bet is stored but never counted as turnover.
func (p *Player) applyBet(idHash uint64, t, amountEUR int64, voided bool, now int64) {
	if !voided && t >= p.LastDepositT {
		p.TurnoverEUR = addSat(p.TurnoverEUR, amountEUR)
	}
	p.RecentBets = append(pruneBets(p.RecentBets, now-RecentBetsRetentionMs),
		Bet{IDHash: idHash, T: t, AmountEUR: amountEUR, Voided: voided})
}

// applyVoid handles a BET_VOIDED. The bet is looked up in the player's recent
// bets, then in refs.
func (p *Player) applyVoid(r *Row, refs map[string]BetRef, pending *PendingVoids) {
	ev := r.Event
	if p.voidBet(HashID(ev.VoidedEventID)) {
		return
	}
	ref, ok := refs[ev.VoidedEventID]
	switch {
	case !ok || ref.Seq > r.Seq:
		pending.Add(ev.VoidedEventID, ev.PlayerID, ev.OccurredAt)
	case ref.PlayerID == ev.PlayerID:
		p.voidOutOfWindow(ref.T, ref.AmountEUR)
	}
}

// voidBet marks the bet with idHash as voided and removes it from turnover
// if it was counted. It returns false when the bet is not in RecentBets.
func (p *Player) voidBet(idHash uint64) bool {
	for i := range p.RecentBets {
		b := &p.RecentBets[i]
		if b.IDHash != idHash {
			continue
		}
		if !b.Voided {
			b.Voided = true
			if b.T >= p.LastDepositT {
				p.TurnoverEUR -= b.AmountEUR
			}
		}
		return true
	}
	return false
}

// voidOutOfWindow handles a void whose bet (at t, amountEUR) is no longer
// in RecentBets: it is removed from turnover if it was counted.
func (p *Player) voidOutOfWindow(t, amountEUR int64) {
	if t >= p.LastDepositT {
		p.TurnoverEUR -= amountEUR
	}
}

// findBet returns the bet with idHash from RecentBets.
func (p *Player) findBet(idHash uint64) (Bet, bool) {
	for _, b := range p.RecentBets {
		if b.IDHash == idHash {
			return b, true
		}
	}
	return Bet{}, false
}

// addSat adds a non-negative amount, saturating at math.MaxInt64 so that huge
// turnovers (above ~9.2e14 EUR) can never wrap negative and fire R2.
func addSat(a, b int64) int64 {
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

func pruneDeclines(s []Decline, cutoff int64) []Decline {
	return slices.DeleteFunc(s, func(d Decline) bool { return d.T < cutoff })
}

func pruneBets(s []Bet, cutoff int64) []Bet {
	return slices.DeleteFunc(s, func(b Bet) bool { return b.T < cutoff })
}

// Snapshot encoding. appendSnapshot and decodeSnapshot are a pair: a field
// added to Player is added to both, in the same order, with a version bump.

func (p *Player) appendSnapshot(b []byte) []byte {
	b = appendVarint(b, p.LastDepositT)
	b = appendVarint(b, p.LastDepositEUR)
	b = appendVarint(b, p.LastDepositSeq)
	b = appendVarint(b, p.TurnoverEUR)
	b = p.PasswordReset.appendSnapshot(b)
	b = p.PayoutMethodAdded.appendSnapshot(b)
	b = appendUvarint(b, uint64(len(p.RecentBets)))
	for _, bet := range p.RecentBets {
		b = binary.LittleEndian.AppendUint64(b, bet.IDHash)
		b = appendVarint(b, bet.T)
		b = appendVarint(b, bet.AmountEUR)
		b = appendBool(b, bet.Voided)
	}
	b = appendDeclines(b, p.Declines)
	b = appendUvarint(b, uint64(len(p.Devices)))
	for _, d := range p.Devices {
		b = appendUvarint(b, uint64(d.Device))
		b = appendVarint(b, d.FirstSeenT)
		b = appendBool(b, d.FirstSeenIsLogin)
	}
	b = appendUvarint(b, uint64(len(p.ApprovedPMs)))
	for _, pm := range p.ApprovedPMs {
		b = appendUvarint(b, uint64(pm))
	}
	return b
}

func (p *Player) decodeSnapshot(d *decoder) {
	p.LastDepositT = d.varint()
	p.LastDepositEUR = d.varint()
	p.LastDepositSeq = d.varint()
	p.TurnoverEUR = d.varint()
	p.PasswordReset.decodeSnapshot(d)
	p.PayoutMethodAdded.decodeSnapshot(d)
	if n := d.count(11); n > 0 {
		p.RecentBets = make([]Bet, n)
		for i := range p.RecentBets {
			p.RecentBets[i] = Bet{IDHash: d.uint64(), T: d.varint(), AmountEUR: d.varint(), Voided: d.bool()}
		}
	}
	p.Declines = decodeDeclines(d)
	if n := d.count(3); n > 0 {
		p.Devices = make([]PlayerDevice, n)
		for i := range p.Devices {
			p.Devices[i] = PlayerDevice{Device: d.uint32(), FirstSeenT: d.varint(), FirstSeenIsLogin: d.bool()}
		}
	}
	if n := d.count(1); n > 0 {
		p.ApprovedPMs = make([]uint32, n)
		for i := range p.ApprovedPMs {
			p.ApprovedPMs[i] = d.uint32()
		}
	}
}
