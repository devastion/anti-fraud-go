package state

import "slices"

// Retention windows, in milliseconds, for pruned per-entity slices.
const (
	DeclinesRetentionMs      = 15 * 60 * 1000
	DevicePlayersRetentionMs = 30 * 24 * 60 * 60 * 1000
)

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

// ApprovedPM records the first approval time for a payment method.
type ApprovedPM struct {
	PM             uint32
	FirstApprovedT int64
}

// Player is the rule state for one player. Timestamps are unix ms.
// The zero value is a player with no history. Events change it only through Apply.
type Player struct {
	settledDeposit  deposit
	settledTurnover turnover
	turnoverFloor   int64
	deposits        depositTail
	debits          []voidDebit
	RecentBets      []Bet
	minBetT         int64 // minimum T in a nonempty RecentBets
	minDebitT       int64 // minimum voidT in a nonempty debits tail

	PasswordReset     MaxTS
	PayoutMethodAdded MaxTS

	Declines    []Decline
	Devices     []PlayerDevice
	ApprovedPMs []ApprovedPM // sorted by PM, unique
}

// Handles are the interned indexes of the device and payment method an event
// refers to. Device is meaningful only when the event has a deviceId, Method
// only for deposit events.
type Handles struct {
	Device, Method uint32
}

// Apply applies one persisted event. refs resolves bets referenced by voids.
// priorVoids supplements pending with earlier owner voids from the log (see
// State.Apply); now is the pruning reference time, not the decision clock.
// A true result means an older-than-frontier deposit reset the settled state.
func (p *Player) Apply(r *Row, h Handles, refs map[string]BetRef, priorVoids map[string]int64, pending *PendingVoids, now int64) bool {
	ev, t := r.Event, r.Event.OccurredAt
	// F = maxOccurredAt - future skew - lateness threshold. A slow
	// request can still arrive below F; State.Apply handles reconstruction.
	frontier := now - LateThresholdMs
	p.compactTurnover(frontier)
	if ev.DeviceID != "" {
		p.seeDevice(h.Device, t, ev.Type == EventLogin)
	}
	switch ev.Type {
	case EventDepositDeclined:
		p.addDecline(t, h.Method, now)
	case EventDepositApproved:
		p.approveMethod(t, h.Method)
		return p.recordDeposit(deposit{t: t, seq: r.Seq, amount: ev.AmountEURE4}, frontier)
	case EventBet:
		voidAt, voided := pending.Take(ev.EventID, ev.PlayerID)
		if prior, ok := priorVoids[ev.EventID]; ok {
			voidAt, voided = prior, true
		}
		p.recordBet(Bet{ID: ev.EventID, T: t, AmountEUR: ev.AmountEURE4, voidT: voidAt, voided: voided}, frontier)
	case EventBetVoided:
		p.applyVoid(r, refs, pending, frontier)
	case EventPasswordReset:
		p.PasswordReset.Observe(t)
	case EventPayoutMethodAdded:
		p.PayoutMethodAdded.Observe(t)
	}
	return false
}

// HasApprovedPM reports whether pm was used in an approved deposit.
func (p *Player) HasApprovedPM(pm uint32) bool {
	_, ok := slices.BinarySearchFunc(p.ApprovedPMs, pm, compareApprovedPM)
	return ok
}

// HasApprovedPMAt reports whether an approval occurred at or before t.
func (p *Player) HasApprovedPMAt(pm uint32, t int64) bool {
	i, ok := slices.BinarySearchFunc(p.ApprovedPMs, pm, compareApprovedPM)
	return ok && p.ApprovedPMs[i].FirstApprovedT <= t
}

func compareApprovedPM(a ApprovedPM, pm uint32) int {
	if a.PM < pm {
		return -1
	}
	if a.PM > pm {
		return 1
	}
	return 0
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

func (p *Player) approveMethod(t int64, pm uint32) {
	if i, ok := slices.BinarySearchFunc(p.ApprovedPMs, pm, compareApprovedPM); !ok {
		p.ApprovedPMs = slices.Insert(p.ApprovedPMs, i, ApprovedPM{PM: pm, FirstApprovedT: t})
	} else if t < p.ApprovedPMs[i].FirstApprovedT {
		p.ApprovedPMs[i].FirstApprovedT = t
	}
}

func pruneDeclines(s []Decline, cutoff int64) []Decline {
	return slices.DeleteFunc(s, func(d Decline) bool { return d.T < cutoff })
}

// Snapshot encoding. appendSnapshot and decodeSnapshot are a pair: a field
// added to Player is added to both, in the same order, with a version bump.

func (p *Player) appendSnapshot(b []byte) []byte {
	b = p.appendTurnover(b)
	b = p.PasswordReset.appendSnapshot(b)
	b = p.PayoutMethodAdded.appendSnapshot(b)
	b = appendDeclines(b, p.Declines)
	b = appendUvarint(b, uint64(len(p.Devices)))
	for _, d := range p.Devices {
		b = appendUvarint(b, uint64(d.Device))
		b = appendVarint(b, d.FirstSeenT)
		b = appendBool(b, d.FirstSeenIsLogin)
	}
	b = appendUvarint(b, uint64(len(p.ApprovedPMs)))
	for _, pm := range p.ApprovedPMs {
		b = appendUvarint(b, uint64(pm.PM))
		b = appendVarint(b, pm.FirstApprovedT)
	}
	return b
}

func (p *Player) decodeSnapshot(d *decoder) {
	p.decodeTurnover(d)
	p.PasswordReset.decodeSnapshot(d)
	p.PayoutMethodAdded.decodeSnapshot(d)
	p.Declines = decodeDeclines(d)
	if n := d.count(3); n > 0 {
		p.Devices = make([]PlayerDevice, n)
		for i := range p.Devices {
			p.Devices[i] = PlayerDevice{Device: d.uint32(), FirstSeenT: d.varint(), FirstSeenIsLogin: d.bool()}
		}
	}
	if n := d.count(2); n > 0 {
		p.ApprovedPMs = make([]ApprovedPM, n)
		for i := range p.ApprovedPMs {
			p.ApprovedPMs[i] = ApprovedPM{PM: d.uint32(), FirstApprovedT: d.varint()}
		}
	}
}
