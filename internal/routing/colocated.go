package routing

import (
	"net/http"
	"slices"
	"strings"
	"sync/atomic"

	apiv1 "eridian/api/v1"
)

// Colocated lets the edge listeners of a node that also runs the lookup
// role answer the zone hostnames that lookup routes. Clients expect 80
// and 443, and a cloud server forwards exactly those to the edge
// listeners, so without this a node running both roles could serve zone
// requests only on lookup.listen (7402) or a second address. Requests for
// any other host name go to the edge unchanged; the lookup's own
// listeners keep working.
//
// A domain of a site service (delivery mode site, contract v51 section
// 5.1) always stays with the edge: sites are served directly, never
// redirected to <edge>.<edge domain>, because cookies and same-origin
// requests would break. The controller refuses a zone hostname that is a
// site domain (409); this rule holds even should a snapshot carry both.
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

// Wrap returns next, the edge's handler for listener kind, with zone
// hostnames of the registered lookup sent to it instead. Requests that
// stay with the edge for a zone hostname: the pending ACME HTTP-01
// challenge on the plain HTTP listener, and any request for a domain of a
// site service the node's snapshot holds. A nil Colocated returns next.
func (c *Colocated) Wrap(kind apiv1.ListenerKind, next http.Handler) http.Handler {
	if c == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if x := c.p.Load(); x != nil && x.l.Answers(r.Host) && !x.l.SiteDomain(r.Host) && !(kind == apiv1.ListenerHTTP && x.l.pendingChallenge(r)) {
			x.h.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// SiteDomain reports whether host (a Host header, port allowed) is a
// domain of a site service in the node's current snapshot: the edge
// answers it directly (contract v51 section 5.1).
func (l *Lookup) SiteDomain(host string) bool {
	if l == nil || l.Snapshots == nil {
		return false
	}
	snap, ok := l.Snapshots.Snapshot()
	if !ok {
		return false
	}
	h := requestHost(host)
	for _, sv := range snap.Services {
		if sv.Delivery.Site() && slices.Contains(sv.Domains, h) {
			return true
		}
	}
	return false
}

// pendingChallenge reports whether r fetches an ACME challenge the
// node's snapshot holds for the requested host (publish.Edge answers it).
func (l *Lookup) pendingChallenge(r *http.Request) bool {
	token, ok := strings.CutPrefix(r.URL.Path, apiv1.ACMEChallengePath)
	if !ok || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		return false
	}
	snap, ok := l.Snapshots.Snapshot()
	h := requestHost(r.Host)
	return ok && slices.ContainsFunc(snap.Challenges, func(c apiv1.NodeChallenge) bool { return c.Domain == h && c.Token == token })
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
