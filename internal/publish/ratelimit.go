package publish

import (
	"hash/maphash"
	"math/bits"
	"net/http"
	"net/netip"
	"strconv"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
)

// Rate limits (package E, contract section 10.4): a token bucket per service
// and client on this edge alone. Limits lower load; they are no protection
// against distributed attacks.

const rateLimitBuilt = true

const (
	rateShards = 64
	// maxShardBuckets bounds the memory: 65536 buckets per edge, whatever
	// the number of addresses.
	maxShardBuckets = 1024

	reasonRateLimited = "rate_limited"
)

// rateRule is rate_limit as compiled for one service.
type rateRule struct {
	every time.Duration // one token per every
	burst time.Duration // time to fill an empty bucket: requests * every
}

func compileRate(sv *apiv1.NodeService) (*rateRule, error) {
	l := sv.RateLimit
	if l == nil {
		return nil, nil
	}
	if err := l.Validate(); err != nil {
		return nil, err
	}
	every := time.Duration(l.WindowSeconds) * time.Second / time.Duration(l.Requests)
	return &rateRule{every: every, burst: every * time.Duration(l.Requests)}, nil
}

// bucketKey is a client of a service: an IPv4 address, or an IPv6 /64, which
// is what one customer connection usually gets.
type bucketKey struct {
	service string
	ip      [16]byte
}

func rateKey(service string, a netip.Addr) bucketKey {
	k := bucketKey{service: service, ip: a.As16()} // zero for an unknown address: they share one bucket
	if a.Is6() && !a.Is4In6() {
		clear(k.ip[8:])
	}
	return k
}

// bucket is a token bucket, stored as the time it will be full again. A full
// bucket is one whose time has passed. burst is the one of the rule it was
// used with: when the limit changes, the used share of the old one counts as
// the same share of the new one.
type bucket struct {
	key        bucketKey
	full       time.Duration
	burst      time.Duration
	prev, next *bucket // most recently used first
}

type rateShard struct {
	mu      sync.Mutex
	buckets map[bucketKey]*bucket
	lru     bucket // ring head; lru.prev is the least recently used
	// idleAt is a time before which no bucket is full, so a shard under
	// attack is not searched for idle ones with every new address.
	idleAt time.Duration
}

// rateLimiter holds an edge's buckets; the zero value is ready. It belongs
// to the Edge, not to the compiled rules, so that a new snapshot resets
// nothing.
type rateLimiter struct {
	shards [rateShards]rateShard
	// clock is time since some start (tests); nil: the monotonic clock,
	// which changes of the system time do not move.
	clock func() time.Duration
}

var (
	rateSeed  = maphash.MakeSeed()
	rateStart = time.Now()
)

func (s *rateShard) unlink(b *bucket) { b.prev.next, b.next.prev = b.next, b.prev }

func (s *rateShard) touch(b *bucket) {
	b.prev, b.next = &s.lru, s.lru.next
	b.prev.next, b.next.prev = b, b
}

// makeRoom drops the full buckets, which say nothing a new one would not,
// or else the least recently used one.
func (s *rateShard) makeRoom(now time.Duration) {
	if s.idleAt <= now {
		s.idleAt = 1<<63 - 1
		for k, b := range s.buckets {
			if b.full <= now {
				s.unlink(b)
				delete(s.buckets, k)
			} else {
				s.idleAt = min(s.idleAt, b.full)
			}
		}
	}
	if len(s.buckets) >= maxShardBuckets {
		old := s.lru.prev
		s.unlink(old)
		delete(s.buckets, old.key)
	}
}

// scaled is used/was of now, rounded up so that no change of the limit adds
// a token.
func scaled(used, was, now time.Duration) time.Duration {
	hi, lo := bits.Mul64(uint64(used), uint64(now))
	q, rest := bits.Div64(hi, lo, uint64(was)) // used <= was, so it fits
	if rest > 0 {
		q++
	}
	return time.Duration(q)
}

// take takes a token of client addr of service. Without one it returns the
// time until there is.
func (l *rateLimiter) take(service string, addr netip.Addr, rule *rateRule) (wait time.Duration) {
	key := rateKey(service, addr)
	s := &l.shards[maphash.Bytes(rateSeed, key.ip[:])%rateShards]
	s.mu.Lock()
	defer s.mu.Unlock()
	// Read under the lock, so time does not go back within a shard.
	now := time.Since(rateStart)
	if l.clock != nil {
		now = l.clock()
	}
	b := s.buckets[key]
	if b == nil {
		if s.buckets == nil {
			s.buckets = map[bucketKey]*bucket{}
			s.lru.prev, s.lru.next = &s.lru, &s.lru
		}
		if len(s.buckets) >= maxShardBuckets {
			s.makeRoom(now)
		}
		b = &bucket{key: key, full: now, burst: rule.burst}
		s.buckets[key] = b
	} else {
		s.unlink(b)
	}
	s.touch(b)
	// Not in the past, and no emptier than empty.
	used := min(max(b.full-now, 0), b.burst)
	if b.burst != rule.burst {
		used = scaled(used, b.burst, rule.burst)
		b.burst = rule.burst
	}
	full := now + used
	if wait = full + rule.every - rule.burst - now; wait > 0 {
		b.full = full
		s.idleAt = min(s.idleAt, full)
		return wait
	}
	b.full = full + rule.every
	s.idleAt = min(s.idleAt, b.full)
	return 0
}

// checkRate is step 10. Every request that comes this far costs one token,
// whatever its method and answer.
func (e *Edge) checkRate(w http.ResponseWriter, r *http.Request, st *reqState) bool {
	rule := st.rt.rules.rate
	if rule == nil {
		return false
	}
	wait := e.limits.take(st.rt.svc.ServiceID, st.clientAddr(r), rule)
	if wait <= 0 {
		return false
	}
	st.reason = reasonRateLimited
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Retry-After", strconv.FormatInt(int64((wait+time.Second-1)/time.Second), 10)) // rounded up, so at least 1
	writeStatus(w, http.StatusTooManyRequests, apiv1.CodeResourceExhausted, "too many requests from this address; try again later")
	return true
}

func previewRateLimit(in *previewInput) ([]apiv1.ValidationProblem, error) {
	if in.next.RateLimit == nil || in.next.Access != nil { // previewAccess says it, too
		return nil, nil
	}
	return []apiv1.ValidationProblem{clientAddressNote("rate_limit")}, nil
}
