package routing

import (
	"net/http"
	"sync/atomic"
)

// Colocated lets the edge listeners of a node that also runs the lookup
// role answer the zone hostnames that lookup routes. Clients expect 80
// and 443, and a cloud server forwards exactly those to the edge
// listeners, so without this a node running both roles could serve zone
// requests only on lookup.listen (7402) or a second address. Requests for
// any other host name go to the edge unchanged; the lookup's own
// listeners keep working.
type Colocated struct {
	p atomic.Pointer[colocated]
}

type colocated struct {
	l *Lookup
	h http.Handler
}

// Set registers the node's lookup.
func (c *Colocated) Set(l *Lookup) {
	if c == nil || l == nil {
		return
	}
	c.p.Store(&colocated{l: l, h: l.Handler()})
}

// Wrap returns next with zone hostnames of the registered lookup sent to
// it instead. A nil Colocated returns next.
func (c *Colocated) Wrap(next http.Handler) http.Handler {
	if c == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if x := c.p.Load(); x != nil && x.l.Answers(r.Host) {
			x.h.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Answers reports whether host (a Host header, port allowed) is the zone
// hostname of a route this lookup holds in its current snapshot.
func (l *Lookup) Answers(host string) bool {
	if l == nil || l.Snapshots == nil {
		return false
	}
	snap, ok := l.Snapshots.Snapshot()
	if !ok {
		return false
	}
	h := requestHost(host)
	for _, r := range snap.Routes {
		if r.Hostname == h {
			return true
		}
	}
	return false
}
