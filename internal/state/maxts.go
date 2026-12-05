package state

// MaxTS is a max-of timestamp that also keeps the second-highest distinct
// value, so that one event dated in the future (up to 5 min ahead is accepted)
// cannot hide an earlier in-window one. It holds the top two of the set of
// observed values, so it does not depend on the order of observation. Zero
// means never.
type MaxTS struct {
	Last, Prev int64
}

// Observe records t.
func (m *MaxTS) Observe(t int64) {
	switch {
	case t > m.Last:
		m.Prev, m.Last = m.Last, t
	case t < m.Last && t > m.Prev:
		m.Prev = t
	}
}

// AtOrBefore returns the highest tracked value that is not after now: Last, or
// Prev when Last lies in the future. It returns a value after now only when
// both do, which no window check accepts.
func (m MaxTS) AtOrBefore(now int64) int64 {
	if m.Last <= now {
		return m.Last
	}
	return m.Prev
}

func (m MaxTS) appendSnapshot(b []byte) []byte {
	b = appendVarint(b, m.Last)
	return appendVarint(b, m.Prev)
}

func (m *MaxTS) decodeSnapshot(d *decoder) {
	m.Last = d.varint()
	m.Prev = d.varint()
}
