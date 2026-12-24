package nameserver

import (
	"hash/maphash"
	"net/netip"
	"sync"
	"time"
)

// DefaultRateLimit is the UDP answers per second per client prefix (/24
// IPv4, /56 IPv6) before the limiter steps in (contract 7.4).
const DefaultRateLimit = 200

type verdict int

const (
	allow verdict = iota
	slip          // answer with an empty truncated reply: a real client retries over TCP
	drop
)

const (
	rlShards     = 16
	rlShardLimit = 4096 // prefixes tracked per shard
)

// rateLimiter counts UDP answers per client prefix in one-second windows.
// Over the limit every second answer is a truncated empty reply and the
// rest are dropped, so a spoofed victim gets almost nothing while a real
// client behind the prefix can still retry over TCP.
type rateLimiter struct {
	limit  int
	seed   maphash.Seed
	shards [rlShards]rlShard
}

type rlShard struct {
	mu    sync.Mutex
	m     map[netip.Addr]*rlBucket
	swept int64 // second of the last sweep of a full shard
}

type rlBucket struct {
	sec int64
	n   int
}

func newRateLimiter(limit int) *rateLimiter {
	r := &rateLimiter{limit: limit, seed: maphash.MakeSeed()}
	for i := range r.shards {
		r.shards[i].m = map[netip.Addr]*rlBucket{}
	}
	return r
}

// prefix is the client's limiting prefix: /24 for IPv4, /56 for IPv6.
func prefix(a netip.Addr) netip.Addr {
	a = a.Unmap().WithZone("")
	bits := 56
	if a.Is4() {
		bits = 24
	}
	p, err := a.Prefix(bits)
	if err != nil {
		return a
	}
	return p.Addr()
}

func (r *rateLimiter) check(client netip.Addr, now time.Time) verdict {
	if r == nil || r.limit <= 0 || !client.IsValid() {
		return allow
	}
	k := prefix(client)
	b16 := k.As16()
	sh := &r.shards[maphash.Bytes(r.seed, b16[:])%rlShards]
	sec := now.Unix()
	sh.mu.Lock()
	defer sh.mu.Unlock()
	b := sh.m[k]
	if b == nil {
		// A full shard is swept at most once a second (not per packet: a
		// flood of fresh prefixes must not cost a map walk each).
		if len(sh.m) >= rlShardLimit && sh.swept < sec {
			sh.swept = sec
			for p, o := range sh.m {
				if o.sec < sec {
					delete(sh.m, p)
				}
			}
		}
		if len(sh.m) >= rlShardLimit {
			// Flooded with fresh prefixes (spoofed sources): an untracked
			// prefix gets only an empty truncated reply, never a full answer,
			// so rotating sources cannot bypass the limit (card D8 security
			// review). Real resolvers retry over TCP.
			return slip
		}
		b = &rlBucket{sec: sec}
		sh.m[k] = b
	}
	if b.sec != sec {
		b.sec, b.n = sec, 0
	}
	b.n++
	over := b.n - r.limit
	switch {
	case over <= 0:
		return allow
	case over%2 == 1:
		return slip
	}
	return drop
}

// prune forgets prefixes idle for more than a second.
func (r *rateLimiter) prune(now time.Time) {
	if r == nil {
		return
	}
	sec := now.Unix()
	for i := range r.shards {
		sh := &r.shards[i]
		sh.mu.Lock()
		for p, b := range sh.m {
			if b.sec < sec-1 {
				delete(sh.m, p)
			}
		}
		sh.mu.Unlock()
	}
}
