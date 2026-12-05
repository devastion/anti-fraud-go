package state

// PendingVoidsRetentionMs is how long a pending void is cached in memory.
const PendingVoidsRetentionMs = 60 * 60 * 1000

// pendingVoid is a void waiting for its bet.
type pendingVoid struct {
	player string // playerId of the BET_VOIDED event
	t      int64  // void occurredAt (unix ms)
}

// PendingVoids holds voids that arrived before their bet, keyed by the bet's
// eventId. Not safe for concurrent use; only the writer touches it.
type PendingVoids struct {
	m map[string]map[string]pendingVoid
}

// NewPendingVoids returns an empty set.
func NewPendingVoids() *PendingVoids {
	return &PendingVoids{m: make(map[string]map[string]pendingVoid)}
}

// Add records a void by playerID for betID that occurred at t.
func (pv *PendingVoids) Add(betID, playerID string, t int64) {
	if pv.m[betID] == nil {
		pv.m[betID] = make(map[string]pendingVoid)
	}
	pv.m[betID][playerID] = pendingVoid{player: playerID, t: t}
}

// Take removes all candidates for the arrived bet and reports whether its owner
// had a pending void, returning its occurrence time. Candidates belonging
// to other players cannot apply.
func (pv *PendingVoids) Take(betID, playerID string) (int64, bool) {
	v, ok := pv.m[betID][playerID]
	delete(pv.m, betID)
	return v.t, ok
}

// Prune drops voids that occurred more than PendingVoidsRetentionMs before now.
func (pv *PendingVoids) Prune(now int64) {
	cutoff := now - PendingVoidsRetentionMs
	for id, candidates := range pv.m {
		for player, v := range candidates {
			if v.t < cutoff {
				delete(candidates, player)
			}
		}
		if len(candidates) == 0 {
			delete(pv.m, id)
		}
	}
}

// Len returns the number of pending voids.
func (pv *PendingVoids) Len() int {
	n := 0
	for _, candidates := range pv.m {
		n += len(candidates)
	}
	return n
}
