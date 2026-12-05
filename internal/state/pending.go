package state

// PendingVoidsRetentionMs is how long a void waits for its bet.
const PendingVoidsRetentionMs = 60 * 60 * 1000

// pendingVoid is a void waiting for its bet.
type pendingVoid struct {
	player string // playerId of the BET_VOIDED event
	t      int64  // void occurredAt (unix ms)
}

// PendingVoids holds voids that arrived before their bet, keyed by the bet's
// eventId. Not safe for concurrent use; only the writer touches it.
type PendingVoids struct {
	m map[string]pendingVoid
}

// NewPendingVoids returns an empty set.
func NewPendingVoids() *PendingVoids {
	return &PendingVoids{m: make(map[string]pendingVoid)}
}

// Add records a void by playerID for betID that occurred at t.
func (pv *PendingVoids) Add(betID, playerID string, t int64) {
	pv.m[betID] = pendingVoid{player: playerID, t: t}
}

// Take removes the void pending for betID and reports whether there was one
// from playerID. A void from another player does not apply to this bet (as
// for a bet found in memory) and stays pending until it is pruned.
func (pv *PendingVoids) Take(betID, playerID string) bool {
	if v, ok := pv.m[betID]; !ok || v.player != playerID {
		return false
	}
	delete(pv.m, betID)
	return true
}

// Prune drops voids that occurred more than PendingVoidsRetentionMs before now.
func (pv *PendingVoids) Prune(now int64) {
	cutoff := now - PendingVoidsRetentionMs
	for id, v := range pv.m {
		if v.t < cutoff {
			delete(pv.m, id)
		}
	}
}

// Len returns the number of pending voids.
func (pv *PendingVoids) Len() int { return len(pv.m) }
