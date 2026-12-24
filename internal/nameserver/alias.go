package nameserver

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/miekg/dns"
)

// ALIAS answers (contract 7.4): addresses of a target outside the served
// domains come from the system resolver, cached for min(set TTL, 300 s) and
// at least 30 s. When a refresh fails, the last answer is served for up to
// one hour after it went stale, then the query fails (SERVFAIL).
const (
	aliasMaxTTL   = 300 * time.Second
	aliasMinTTL   = 30 * time.Second
	aliasStaleFor = time.Hour
	// aliasWait is how long a query waits for a lookup it needs.
	aliasWait = 2 * time.Second
	// aliasLookupTimeout bounds one resolver lookup.
	aliasLookupTimeout = 5 * time.Second
	// aliasRetry spaces lookups of a failing target.
	aliasRetry = 5 * time.Second
	// aliasMaxEntries bounds the cache (targets come from delivered
	// content, so this is never reached in practice).
	aliasMaxEntries = 8192
)

// ResolveFunc looks up host's addresses; network is "ip4" or "ip6"
// (net.Resolver.LookupNetIP).
type ResolveFunc func(ctx context.Context, network, host string) ([]netip.Addr, error)

type aliasKey struct {
	target string
	qtype  uint16
}

type aliasEntry struct {
	addrs   []netip.Addr
	have    bool
	fresh   time.Time // answer valid until
	retryAt time.Time // no lookup before (after a failure)
	used    time.Time
	busy    chan struct{} // closed when the lookup in flight ends
}

type aliasCache struct {
	resolve ResolveFunc
	now     func() time.Time
	onPanic func(any)

	mu      sync.Mutex
	entries map[aliasKey]*aliasEntry
}

func newAliasCache(resolve ResolveFunc, now func() time.Time) *aliasCache {
	if resolve == nil {
		resolve = net.DefaultResolver.LookupNetIP
	}
	return &aliasCache{resolve: resolve, now: now, entries: map[aliasKey]*aliasEntry{}}
}

func aliasTTL(setTTL uint32) time.Duration {
	return min(max(time.Duration(setTTL)*time.Second, aliasMinTTL), aliasMaxTTL)
}

// get returns target's addresses of qtype; ok false: none known.
func (c *aliasCache) get(target string, qtype uint16, setTTL uint32) ([]netip.Addr, bool) {
	k := aliasKey{strings.ToLower(target), qtype}
	now := c.now()
	c.mu.Lock()
	e := c.entries[k]
	if e == nil {
		if len(c.entries) >= aliasMaxEntries {
			c.pruneLocked(now, true)
		}
		e = &aliasEntry{}
		if len(c.entries) < aliasMaxEntries {
			c.entries[k] = e
		}
	}
	e.used = now
	if e.have && now.Before(e.fresh) {
		addrs := e.addrs
		c.mu.Unlock()
		return addrs, true
	}
	stale := e.have && now.Before(e.fresh.Add(aliasStaleFor))
	var busy chan struct{}
	switch {
	case e.busy != nil:
		// Only the query that started the lookup waits for it: the others
		// fail at once, so a slow or hanging resolver cannot hold every
		// UDP worker of the socket (all domains would stop answering).
	case now.Before(e.retryAt):
	default:
		busy = make(chan struct{})
		e.busy = busy
		go c.refresh(k, e, setTTL, busy)
	}
	if stale || busy == nil {
		addrs := e.addrs
		c.mu.Unlock()
		return addrs, stale // stale: served while the refresh runs
	}
	c.mu.Unlock()
	t := time.NewTimer(aliasWait)
	defer t.Stop()
	select {
	case <-busy:
	case <-t.C:
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if e.have && c.now().Before(e.fresh.Add(aliasStaleFor)) {
		return e.addrs, true
	}
	return nil, false
}

func (c *aliasCache) refresh(k aliasKey, e *aliasEntry, setTTL uint32, busy chan struct{}) {
	var (
		addrs []netip.Addr
		err   error
	)
	func() {
		defer func() {
			if r := recover(); r != nil {
				err = errors.New("resolver panicked")
				if c.onPanic != nil {
					c.onPanic(r)
				}
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), aliasLookupTimeout)
		defer cancel()
		network := "ip4"
		if k.qtype == dns.TypeAAAA {
			network = "ip6"
		}
		addrs, err = c.resolve(ctx, network, k.target)
	}()
	var de *net.DNSError
	if err != nil && errors.As(err, &de) && de.IsNotFound {
		addrs, err = nil, nil // the target has no such addresses: an empty answer
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if err != nil {
		e.retryAt = now.Add(aliasRetry)
	} else {
		var keep []netip.Addr
		for _, a := range addrs {
			a = a.Unmap()
			if (k.qtype == dns.TypeA) == a.Is4() && a.Zone() == "" {
				keep = append(keep, a)
			}
		}
		e.addrs, e.have, e.fresh, e.retryAt = keep, true, now.Add(aliasTTL(setTTL)), time.Time{}
	}
	e.busy = nil
	close(busy)
}

// prune drops entries nobody asked for since they went stale.
func (c *aliasCache) prune() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pruneLocked(c.now(), false)
}

func (c *aliasCache) pruneLocked(now time.Time, hard bool) {
	for k, e := range c.entries {
		if e.busy != nil {
			continue
		}
		if now.After(e.fresh.Add(aliasStaleFor)) && (hard || now.Sub(e.used) > 10*time.Minute) {
			delete(c.entries, k)
		}
	}
}
