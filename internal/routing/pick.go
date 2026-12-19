package routing

import (
	"crypto/sha256"
	"encoding/binary"
	"maps"
	"slices"
	"strings"
	"sync"

	apiv1 "meridian/api/v1"
)

// candidate is one ready edge holding the requested file.
type candidate struct {
	NodeID string
	// Conns is the edge's last reported in-flight count plus the
	// redirects this lookup issued to it since that report.
	Conns int64
	// Util is the recent outbound rate relative to capacity (0..).
	Util float64
	// Weight follows capacity (MiB/s, at least 1).
	Weight int64
}

// wrrState keeps smooth weighted round robin counters per route.
type wrrState struct {
	mu  sync.Mutex
	cur map[string]map[string]int64 // route -> node -> current weight
}

func byNode(a, b candidate) int { return strings.Compare(a.NodeID, b.NodeID) }

// rendezvous is the consistent-hash score of node for key.
func rendezvous(key, node string) uint64 {
	h := sha256.Sum256([]byte(key + "\x00" + node))
	return binary.BigEndian.Uint64(h[:8])
}

// pick chooses one of cands (non-empty) by strategy. key is the
// share-relative path (consistent hash); route keys round robin state.
func (w *wrrState) pick(strategy apiv1.RoutingStrategy, cands []candidate, route, key string) candidate {
	return w.choose(strategy, cands, route, key, false)
}

// peek is pick without advancing round robin state: the choice the next
// request would get (traced requests, card 29).
func (w *wrrState) peek(strategy apiv1.RoutingStrategy, cands []candidate, route, key string) candidate {
	return w.choose(strategy, cands, route, key, true)
}

func (w *wrrState) choose(strategy apiv1.RoutingStrategy, cands []candidate, route, key string, dry bool) candidate {
	cs := slices.Clone(cands)
	slices.SortFunc(cs, byNode)
	switch strategy {
	case apiv1.StrategyLeastConnections:
		return slices.MinFunc(cs, func(a, b candidate) int {
			if a.Conns != b.Conns {
				return cmpInt(a.Conns, b.Conns)
			}
			if a.Util != b.Util {
				return cmpFloat(a.Util, b.Util)
			}
			return byNode(a, b)
		})
	case apiv1.StrategyConsistentHash:
		return slices.MaxFunc(cs, func(a, b candidate) int {
			ha, hb := rendezvous(key, a.NodeID), rendezvous(key, b.NodeID)
			if ha != hb {
				if ha < hb {
					return -1
				}
				return 1
			}
			return byNode(b, a)
		})
	case apiv1.StrategyWeightedRoundRobin:
		return w.next(route, cs, dry)
	}
	return slices.MinFunc(cs, func(a, b candidate) int {
		if a.Util != b.Util {
			return cmpFloat(a.Util, b.Util)
		}
		if a.Conns != b.Conns {
			return cmpInt(a.Conns, b.Conns)
		}
		return byNode(a, b)
	})
}

// next is smooth weighted round robin (nginx): every candidate gains its
// weight, the largest current value wins and pays the total. Counters of
// nodes that are not candidates this time stay as they are. dry computes
// the choice without changing the counters.
func (w *wrrState) next(route string, cs []candidate, dry bool) candidate {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cur == nil {
		w.cur = map[string]map[string]int64{}
	}
	cur := w.cur[route]
	if dry {
		cur = maps.Clone(cur)
	}
	if cur == nil {
		cur = map[string]int64{}
		if !dry {
			w.cur[route] = cur
		}
	}
	var total int64
	best := -1
	for i, c := range cs {
		wt := max(c.Weight, 1)
		total += wt
		cur[c.NodeID] += wt
		if best < 0 || cur[c.NodeID] > cur[cs[best].NodeID] {
			best = i
		}
	}
	cur[cs[best].NodeID] -= total
	return cs[best]
}

// forget drops round robin state of routes not in keep.
func (w *wrrState) forget(keep map[string]bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for r := range w.cur {
		if !keep[r] {
			delete(w.cur, r)
		}
	}
}

func cmpInt(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func cmpFloat(a, b float64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}
