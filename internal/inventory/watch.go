package inventory

import "sync"

// maxPendingHints bounds the coalesced hint set; beyond it the watcher asks
// for a full reconcile instead of growing without bound.
const maxPendingHints = 4096

// watcher turns native filesystem change notifications into directory
// hints. Hints are advisory: periodic full scans remain the source of truth,
// so lost or coalesced events only delay detection.
type watcher interface {
	// add registers a directory seen by the scanner (no-op for recursive
	// watchers).
	add(osDir, rel string)
	// beginEpoch / sweep bracket a full scan: watches not re-added since
	// beginEpoch are dropped by sweep (dirs moved out or deleted).
	beginEpoch()
	sweep()
	// signal fires (coalesced) when hints are pending; drain takes them.
	signal() <-chan struct{}
	drain() (dirs []string, full bool)
	close() error
}

// hintSet coalesces hints between scans with bounded memory.
type hintSet struct {
	mu   sync.Mutex
	dirs map[string]bool
	full bool
	sig  chan struct{}
}

func newHintSet() *hintSet {
	return &hintSet{dirs: map[string]bool{}, sig: make(chan struct{}, 1)}
}

func (h *hintSet) dir(d string) {
	h.mu.Lock()
	if !h.full {
		if len(h.dirs) >= maxPendingHints {
			h.full, h.dirs = true, map[string]bool{}
		} else {
			h.dirs[d] = true
		}
	}
	h.mu.Unlock()
	h.wake()
}

func (h *hintSet) all() {
	h.mu.Lock()
	h.full, h.dirs = true, map[string]bool{}
	h.mu.Unlock()
	h.wake()
}

func (h *hintSet) wake() {
	select {
	case h.sig <- struct{}{}:
	default:
	}
}

func (h *hintSet) signal() <-chan struct{} { return h.sig }

func (h *hintSet) drain() ([]string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	full := h.full
	var out []string
	for d := range h.dirs {
		out = append(out, d)
	}
	h.full, h.dirs = false, map[string]bool{}
	return out, full
}
