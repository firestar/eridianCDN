package shares

import (
	"maps"
	"slices"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
)

// Bounds on listing and downloading share files (contract v46).
const (
	// maxDownloads bounds the downloads running at once, and
	// maxUserDownloads those of one user (all sessions and credentials).
	maxDownloads     = 16
	maxUserDownloads = 6
	// maxLists and maxUserLists bound list requests likewise.
	maxLists     = 16
	maxUserLists = 4
	// maxListAnswers bounds the member pages held at once by all lists
	// together, each at most apiv1.MaxShareFileOpResultBytes on the wire.
	maxListAnswers = 32
)

var (
	// clientIdle ends a download whose caller takes nothing for this long.
	// A full send buffer accepts more only once about a third of it (some
	// 1.4 of 4 MiB) has drained: at minRate that takes under 3 minutes, so
	// a slow caller that keeps reading is never taken for a stalled one.
	clientIdle = 3 * time.Minute
	// After rateGrace a download must have reached minRate on average.
	rateGrace       = 2 * time.Minute
	minRate   int64 = apiv1.MinShareDownloadRate
)

// slots counts what runs now, in all and per user.
type slots struct {
	total, each int
	what        string // "downloads"

	mu   sync.Mutex
	used int
	by   map[string]int
}

func newSlots(what string, total, each int) *slots {
	return &slots{what: what, total: total, each: each, by: map[string]int{}}
}

// take occupies a slot for who until release is called (once).
func (s *slots) take(who apiv1.Actor) (release func(), err error) {
	key := string(who.Kind) + "/" + who.ID
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.by[key] >= s.each:
		return nil, apiv1.Errorf(apiv1.CodeResourceExhausted, "you already have %d %s running, the most one user may; wait for one to finish, then try again", s.each, s.what)
	case s.used >= s.total:
		return nil, apiv1.Errorf(apiv1.CodeResourceExhausted, "%d %s are already running on this controller; try again in a few seconds", s.total, s.what)
	}
	s.used++
	s.by[key]++
	return sync.OnceFunc(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.used--
		if s.by[key]--; s.by[key] == 0 {
			delete(s.by, key)
		}
	}), nil
}

// writeDeadline is when a download's next write must be done: the caller
// may pause for clientIdle, but by the time sent bytes (this write
// included) are out, minRate must hold for all but the grace period.
func writeDeadline(start, now time.Time, sent int64) time.Time {
	idle := now.Add(clientIdle)
	rate := start.Add(rateGrace + time.Duration(float64(sent)/float64(minRate)*float64(time.Second)))
	if rate.Before(idle) {
		return rate
	}
	return idle
}

// pageMerge merges member pages (path order, same start) into the share's
// current files as they come in. It keeps no more than about two pages of
// paths, and per path only the versions that can still be current, however
// many members answer.
type pageMerge struct {
	limit int
	// horizon ends the page ("" = open): paths beyond it are left for the
	// next one, as the member whose page ended there may know them.
	horizon string
	copies  map[string][]held
}

func newPageMerge(limit int) *pageMerge {
	return &pageMerge{limit: limit, copies: map[string][]held{}}
}

func (m *pageMerge) end(at string) {
	if m.horizon == "" || at < m.horizon {
		m.horizon = at
		maps.DeleteFunc(m.copies, func(p string, _ []held) bool { return p > at })
	}
}

func (m *pageMerge) add(a answer) {
	if n := len(a.res.Files); a.res.More && n > 0 {
		m.end(a.res.Files[n-1].Path)
	}
	for _, f := range a.res.Files {
		if m.horizon == "" || f.Path <= m.horizon {
			m.copies[f.Path] = addCopy(m.copies[f.Path], held{a.node, f})
		}
	}
	if len(m.copies) > 2*m.limit {
		m.cut()
	}
}

// cut ends the page after limit paths.
func (m *pageMerge) cut() []string {
	paths := slices.Sorted(maps.Keys(m.copies))
	if len(paths) > m.limit {
		paths = paths[:m.limit]
		m.end(paths[m.limit-1])
	}
	return paths
}

// page returns the merged page and the cursor of the next one ("" at the
// end).
func (m *pageMerge) page() (items []apiv1.ShareFileEntry, next string) {
	items = []apiv1.ShareFileEntry{}
	for _, p := range m.cut() {
		if cur, _, ok := current(m.copies[p]); ok {
			items = append(items, public(cur.ShareFileEntry))
		}
	}
	return items, m.horizon
}

// addCopy adds h to the copies of a path, leaving out those current would
// pass over because of another: older versions, a tombstone with a live
// copy's history (see current) and repeats, of which the latest mtime
// stays.
func addCopy(cs []held, h held) []held {
	for i, o := range cs {
		switch h.Version.Compare(o.Version) {
		case apiv1.VersionBefore:
			return cs
		case apiv1.VersionEqual:
			if h.Deleted {
				return cs
			}
			if !o.Deleted && o.SHA256 == h.SHA256 {
				if h.ModTime.After(o.ModTime) {
					cs[i] = h
				}
				return cs
			}
		}
	}
	cs = slices.DeleteFunc(cs, func(o held) bool {
		c := o.Version.Compare(h.Version)
		return c == apiv1.VersionBefore || (c == apiv1.VersionEqual && o.Deleted)
	})
	return append(cs, h)
}
