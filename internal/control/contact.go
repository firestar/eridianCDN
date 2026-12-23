package control

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// The last controller contact, kept across restarts. Edges and lookups
// serve a policy only for its lifetime after the last contact; without
// this file a restarted node knew only when its configuration last
// changed and refused everything during an outage.
//
// The file may only ever make a node look longer out of contact than it
// is, never shorter:
//   - it is written after a contact that confirmed the held snapshot, with
//     the time of that contact;
//   - it counts only for the same node, cluster CA and snapshot bytes;
//   - a time in the future is not trusted (the clock went back);
//   - the age is at least the time the host has been up since the contact,
//     whatever the wall clock says. After a reboot that is the uptime, so
//     only a reboot together with a clock set back can hide time, by at
//     most the time the host was off.
//
// Anything else falls back to the snapshot's generated_at.
const (
	contactFile = "last_contact.json"
	// contactEvery bounds the writes: one per 20 s (4,320 a day), plus one
	// per applied snapshot and one at a clean stop. An idle node hears from
	// the controller every 25 s, so each of its contacts is written; with
	// more frequent contacts the file is less than 20 s behind, which ends
	// a policy up to 20 s early after a crash (the shortest lifetime is
	// 60 s).
	contactEvery = 20 * time.Second
)

// contactDoc is last_contact.json.
type contactDoc struct {
	NodeID   string `json:"node_id"`
	CAPin    string `json:"ca_pin"`
	Snapshot string `json:"snapshot_sha256"`
	// At is the node's wall clock at the contact; UptimeMS the host's time
	// since boot, sleep included (0: unknown).
	At       time.Time `json:"at"`
	UptimeMS int64     `json:"uptime_ms"`
}

func snapshotSum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func (a *Agent) hostUptime() time.Duration {
	if a.uptime != nil {
		return a.uptime()
	}
	return hostUptime()
}

// loadContactLocked returns the persisted contact that confirmed the held
// snapshot, on this process's clock; zero when there is none to trust.
// Callers hold a.mu.
func (a *Agent) loadContactLocked() time.Time {
	b, err := os.ReadFile(filepath.Join(a.Dir, contactFile))
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			a.Logger.Warn("cannot read the last controller contact", "err", err)
		}
		return time.Time{}
	}
	var d contactDoc
	if err := json.Unmarshal(b, &d); err != nil {
		a.Logger.Warn("discarding unreadable last controller contact", "err", err)
		return time.Time{}
	}
	st, ok := a.Identity.State()
	if !ok || d.NodeID != st.NodeID || d.CAPin != st.CAPin || d.Snapshot != a.snapSum || d.At.IsZero() {
		return time.Time{}
	}
	now := a.now()
	age := now.Sub(d.At)
	if age < 0 {
		a.Logger.Warn("last controller contact is in the future; not trusting it", "at", d.At)
		return time.Time{}
	}
	if up, then := a.hostUptime(), time.Duration(d.UptimeMS)*time.Millisecond; up > 0 && then > 0 {
		if up >= then {
			up -= then // same boot, or a longer one: a lower bound either way
		}
		age = max(age, up)
	}
	// Relative to now, so that later clock changes do not count.
	return now.Add(-age)
}

// saveContact persists the last contact that confirmed the held snapshot,
// at most every contactEvery unless the snapshot changed or force is set.
// Only the control loop calls it.
func (a *Agent) saveContact(force bool) {
	a.mu.Lock()
	at, up, sum := a.confirmed, a.confirmedUp, a.snapSum
	due := !at.IsZero() && sum != "" && (sum != a.savedSum || at.Sub(a.saved) >= contactEvery || (force && !at.Equal(a.saved)))
	a.mu.Unlock()
	st, ok := a.Identity.State()
	if !due || !ok {
		return
	}
	b, err := json.Marshal(contactDoc{NodeID: st.NodeID, CAPin: st.CAPin, Snapshot: sum, At: at.UTC(), UptimeMS: up.Milliseconds()})
	if err == nil {
		err = writeFileAtomic(filepath.Join(a.Dir, contactFile), append(b, '\n'))
	}
	if err != nil {
		// The older contact on disk stays: the lifetime only gets shorter.
		a.Logger.Warn("cannot persist the last controller contact", "err", err)
		return
	}
	a.mu.Lock()
	a.saved, a.savedSum = at, sum
	a.mu.Unlock()
}
