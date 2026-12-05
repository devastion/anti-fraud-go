package state

import "slices"

// DevicePlayer records when a player was last seen on a device.
type DevicePlayer struct {
	Player uint32
	Seen   MaxTS
}

// Device is the rule state for one device. The zero value has no history.
type Device struct {
	Declines []Decline
	Players  []DevicePlayer // one entry per player
}

// AddDecline records a DEPOSIT_DECLINED made from this device.
func (d *Device) AddDecline(t int64, pm uint32, now int64) {
	d.Declines = append(pruneDeclines(d.Declines, now-DeclinesRetentionMs), Decline{T: t, PM: pm})
}

// SeePlayer records that player used this device at t (max-of), pruning
// players not seen within DevicePlayersRetentionMs of now.
func (d *Device) SeePlayer(player uint32, t, now int64) {
	cutoff := now - DevicePlayersRetentionMs
	d.Players = slices.DeleteFunc(d.Players, func(e DevicePlayer) bool { return e.Seen.Last < cutoff })
	for i := range d.Players {
		e := &d.Players[i]
		if e.Player == player {
			e.Seen.Observe(t)
			return
		}
	}
	d.Players = append(d.Players, DevicePlayer{Player: player, Seen: MaxTS{Last: t}})
}

// Snapshot encoding: see Player.appendSnapshot.

func (d *Device) appendSnapshot(b []byte) []byte {
	b = appendDeclines(b, d.Declines)
	b = appendUvarint(b, uint64(len(d.Players)))
	for _, e := range d.Players {
		b = appendUvarint(b, uint64(e.Player))
		b = e.Seen.appendSnapshot(b)
	}
	return b
}

func (d *Device) decodeSnapshot(dec *decoder) {
	d.Declines = decodeDeclines(dec)
	if n := dec.count(3); n > 0 {
		d.Players = make([]DevicePlayer, n)
		for i := range d.Players {
			d.Players[i].Player = dec.uint32()
			d.Players[i].Seen.decodeSnapshot(dec)
		}
	}
}
