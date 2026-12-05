package state

import (
	"math"
	"strconv"
	"testing"
	"time"
)

var now = time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC).UnixMilli()

const minute = int64(60 * 1000)

func TestEventTypeRoundTrip(t *testing.T) {
	for et := EventLogin; et <= EventWithdrawalRequested; et++ {
		got, ok := ParseEventType(et.String())
		if !ok || got != et {
			t.Errorf("ParseEventType(%q) = %v, %v; want %v", et.String(), got, ok, et)
		}
	}
	if _, ok := ParseEventType("login"); ok {
		t.Error("ParseEventType is case-sensitive")
	}
}

func TestEventTypeCodesAreStable(t *testing.T) {
	// Persisted as smallint: changing these breaks existing data.
	want := map[EventType]uint8{
		EventLogin: 1, EventPasswordReset: 2, EventDepositAttempt: 3, EventDepositApproved: 4,
		EventDepositDeclined: 5, EventBet: 6, EventWin: 7, EventBetVoided: 8,
		EventPayoutMethodAdded: 9, EventWithdrawalRequested: 10,
	}
	for et, code := range want {
		if uint8(et) != code {
			t.Errorf("%s = %d, want %d", et, et, code)
		}
	}
}

func TestHashIDIsFNV1a(t *testing.T) {
	// Reference values for 64-bit FNV-1a.
	if got := HashID(""); got != 0xcbf29ce484222325 {
		t.Errorf("HashID(\"\") = %#x", got)
	}
	if got := HashID("a"); got != 0xaf63dc4c8601ec8c {
		t.Errorf("HashID(\"a\") = %#x", got)
	}
}

func TestDeclinesArePrunedBeyond15Minutes(t *testing.T) {
	var p Player
	p.addDecline(now-16*minute, 1, now)
	p.addDecline(now-15*minute, 2, now)
	p.addDecline(now, 3, now)
	if len(p.Declines) != 2 || p.Declines[0].PM != 2 {
		t.Fatalf("declines = %+v, want the 15m-old and new ones", p.Declines)
	}
}

func TestTurnoverCompactionKeepsFrontierAndSameTimeBet(t *testing.T) {
	var p Player
	frontier := now - 10*minute
	p.recordDeposit(deposit{t: frontier - 2, seq: 1, amount: 500}, frontier-3)
	p.recordBet(Bet{ID: "old", T: frontier - 1, AmountEUR: 100}, frontier-3)
	p.recordBet(Bet{ID: "edge", T: frontier, AmountEUR: 200}, frontier-3)
	p.compactTurnover(frontier)
	if len(p.RecentBets) != 1 || p.RecentBets[0].ID != "edge" {
		t.Fatalf("bets = %+v, want the frontier bet only", p.RecentBets)
	}
	if gotDep, got := p.TurnoverAt(now); gotDep != 500 || got != 300 {
		t.Fatalf("got deposit %d and turnover %d, want 500 and 300", gotDep, got)
	}
	p.recordDeposit(deposit{t: frontier, seq: 4, amount: 400}, frontier)
	p.compactTurnover(frontier + 1)
	if gotDep, got := p.TurnoverAt(now); gotDep != 400 || got != 200 {
		t.Fatalf("got deposit %d and turnover %d, want 400 and 200", gotDep, got)
	}
}

func TestVoidIsIdempotentWhileBetIsInTail(t *testing.T) {
	var p Player
	p.recordDeposit(deposit{t: now, seq: 1, amount: 100}, now)
	p.recordBet(Bet{ID: "bet", T: now, AmountEUR: 100}, now)
	for _, at := range []int64{now + 10, now} {
		p.applyVoid(&Row{Event: &Event{VoidedEventID: "bet", OccurredAt: at}}, nil, nil, now)
	}
	if _, got := p.TurnoverAt(now); got != 100 {
		t.Fatalf("turnover before the void = %d, want 100", got)
	}
	if _, got := p.TurnoverAt(now + 10); got != 0 {
		t.Fatalf("turnover after the void = %d, want 0", got)
	}
}

func TestTurnoverExactAfterWideBalanceIsDebited(t *testing.T) {
	var p Player
	frontier := now - minute
	p.recordDeposit(deposit{t: frontier - 2, seq: 1, amount: 1000}, frontier-3)
	for i := range 3 {
		// The large bets were still credited when first compacted, but
		// their voids must be subtracted exactly at their occurrence time.
		p.recordBet(Bet{T: frontier - 1, AmountEUR: math.MaxInt64, voided: true, voidT: now + int64(i)}, frontier-3)
	}
	p.recordBet(Bet{T: frontier - 1, AmountEUR: 600}, frontier-3)
	p.compactTurnover(frontier)
	if p.settledTurnover.hi == 0 {
		t.Fatal("test must exercise both words of the settled turnover")
	}
	if _, got := p.TurnoverAt(now - 1); got != math.MaxInt64 {
		t.Fatalf("turnover before debits = %d, want MaxInt64", got)
	}
	if _, got := p.TurnoverAt(now + 2); got != 600 {
		t.Fatalf("turnover after debits = %d, want 600", got)
	}
	p.compactTurnover(now + 3)
	if _, got := p.TurnoverAt(now + 3); got != 600 || len(p.debits) != 0 {
		t.Fatalf("turnover after settling debits = %d, debits = %v", got, p.debits)
	}
}

func TestDevicePlayersPrunedBeyond30Days(t *testing.T) {
	var d Device
	d.SeePlayer(1, now-DevicePlayersRetentionMs-1, now)
	d.SeePlayer(2, now-DevicePlayersRetentionMs, now)
	d.SeePlayer(3, now, now)
	if len(d.Players) != 2 || d.Players[0].Player != 2 {
		t.Fatalf("players = %+v, want players 2 and 3", d.Players)
	}
}

func TestPendingVoids(t *testing.T) {
	pv := NewPendingVoids()
	pv.Add("old", "p1", now-61*minute)
	pv.Add("edge", "p1", now-60*minute)
	pv.Add("new", "p1", now)
	pv.Prune(now)
	if _, ok := pv.Take("old", "p1"); pv.Len() != 2 || ok {
		t.Fatalf("len = %d; void older than 1h should be pruned", pv.Len())
	}
	if _, ok := pv.Take("edge", "p2"); ok {
		t.Fatal("a void by another player must not apply")
	}
	if _, ok := pv.Take("edge", "p1"); ok {
		t.Fatal("bet arrival must discard other players' candidates")
	}
	pv.Add("edge", "p1", now)
	if at, ok := pv.Take("edge", "p1"); !ok || at != now {
		t.Fatalf("Take = %d, %v; want %d, true", at, ok, now)
	}
	if _, ok := pv.Take("edge", "p1"); ok {
		t.Fatal("Take must return true once")
	}
}

func TestMaxTSKeepsTopTwo(t *testing.T) {
	var m MaxTS
	for _, v := range []int64{5, 9, 7, 9, 3} {
		m.Observe(v)
	}
	if m.Last != 9 || m.Prev != 7 {
		t.Fatalf("Last, Prev = %d, %d; want 9, 7", m.Last, m.Prev)
	}
	if got := m.AtOrBefore(8); got != 7 {
		t.Fatalf("AtOrBefore(8) = %d, want 7", got)
	}
	if got := m.AtOrBefore(10); got != 9 {
		t.Fatalf("AtOrBefore(10) = %d, want 9", got)
	}
}

func TestDepositTailCompactsInOccurrenceThenSequenceOrder(t *testing.T) {
	var p Player
	for _, d := range []deposit{
		{t: 30, seq: 1, amount: 300},
		{t: 10, seq: 2, amount: 100},
		{t: 20, seq: 3, amount: 200},
		{t: 10, seq: 4, amount: 110},
	} {
		p.recordDeposit(d, 0)
	}
	p.recordBet(Bet{T: 10, AmountEUR: 10}, 0)
	for _, tc := range []struct{ frontier, amount, turnover int64 }{
		{10, 0, 0}, {11, 110, 10}, {21, 200, 0}, {31, 300, 0},
	} {
		p.compactTurnover(tc.frontier)
		if d, sum := p.TurnoverAt(tc.frontier - 1); d != tc.amount || sum != tc.turnover {
			t.Fatalf("frontier %d: deposit/turnover = %d/%d, want %d/%d", tc.frontier, d, sum, tc.amount, tc.turnover)
		}
	}
	if p.deposits.Len() != 0 {
		t.Fatalf("compacted tail = %v, want empty", p.deposits.items)
	}
}

func TestDepositTailCoalescesSequencesAcrossSnapshotAndSettlement(t *testing.T) {
	st := New()
	// Use a descending insertion order to exercise the index as heap nodes move.
	const timestamps = depositIndexThreshold + 5
	var events []Event
	for offset := timestamps - 1; offset >= 0; offset-- {
		events = append(events, Event{EventID: "initial-" + strconv.Itoa(offset), PlayerID: "p", Type: EventDepositApproved,
			OccurredAt: now + int64(offset), AmountEURE4: 10, PaymentMethodID: "pm1"})
	}
	tie := now + timestamps - 1
	events = append(events,
		Event{EventID: "bet", PlayerID: "p", Type: EventBet, OccurredAt: tie, AmountEURE4: 40},
		Event{EventID: "replacement", PlayerID: "p", Type: EventDepositApproved,
			OccurredAt: tie, AmountEURE4: 50, PaymentMethodID: "pm2"})
	applyAll(st, events, 1)
	restored, err := ReadSnapshot(encode(t, st))
	if err != nil {
		t.Fatal(err)
	}
	for _, projected := range []*State{st, restored} {
		v := projected.Acquire("p", "", "pm1")
		d, sum := v.P.TurnoverAt(tie)
		n, index := v.P.deposits.Len(), len(v.P.deposits.index)
		approved := v.P.HasApprovedPMAt(v.PM, tie)
		v.Release()
		if d != 50 || sum != 40 || n != timestamps || index != timestamps || !approved {
			t.Fatalf("deposit/turnover %d/%d, tail/index %d/%d, old method approved %v", d, sum, n, index, approved)
		}

		// Update the restored index, then settle and apply a same-time approval
		// below the frontier. Neither replacement may reset equal-time bets.
		advance := tie + MaxFutureMs + LateThresholdMs + 1
		applyAll(projected, []Event{
			{EventID: "replace-tail", PlayerID: "p", Type: EventDepositApproved, OccurredAt: tie, AmountEURE4: 60},
			{EventID: "advance", PlayerID: "p", Type: EventWin, OccurredAt: advance},
			{EventID: "replace-settled", PlayerID: "p", Type: EventDepositApproved, OccurredAt: tie, AmountEURE4: 70},
		}, int64(len(events)+1))
		v = projected.Acquire("p", "", "pm2")
		d, sum = v.P.TurnoverAt(advance)
		n, index = v.P.deposits.Len(), len(v.P.deposits.index)
		approved = v.P.HasApprovedPMAt(v.PM, advance)
		v.Release()
		if d != 70 || sum != 40 || n != 0 || index != 0 || !approved {
			t.Fatalf("settled deposit/turnover %d/%d, tail/index %d/%d, second method approved %v", d, sum, n, index, approved)
		}
	}
	if !Equal(st, restored) {
		t.Fatal("snapshot continuation differs from original")
	}
}

func TestDepositTailIgnoresLowerSequenceForSameTime(t *testing.T) {
	var p Player
	for seq := int64(1000); seq > 0; seq-- {
		p.recordDeposit(deposit{t: now, seq: seq, amount: seq}, now)
	}
	if got := p.deposits.Len(); got != 1 {
		t.Fatalf("one occurrence retained %d approvals, want 1", got)
	}
	if amount, _ := p.TurnoverAt(now); amount != 1000 {
		t.Fatalf("deposit = %d, want the amount from the highest sequence", amount)
	}
}
