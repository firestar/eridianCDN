package auth

import (
	"sync"
	"time"
)

// limiter blocks a key after max failures inside window, for window. It is
// in memory: a restart clears it, which is acceptable because the password
// hash cost still bounds guessing speed.
type limiter struct {
	mu     sync.Mutex
	now    func() time.Time
	max    int
	window time.Duration
	keys   map[string]*failures
}

type failures struct {
	n           int
	first       time.Time
	lockedUntil time.Time
}

const maxLimiterKeys = 100_000

func newLimiter(now func() time.Time, max int, window time.Duration) *limiter {
	return &limiter{now: now, max: max, window: window, keys: map[string]*failures{}}
}

// blocked reports how long key stays locked (0 if it may proceed).
func (l *limiter) blocked(key string) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	f := l.keys[key]
	if f == nil {
		return 0
	}
	if d := f.lockedUntil.Sub(l.now()); d > 0 {
		return d
	}
	return 0
}

// fail records a failure for key.
func (l *limiter) fail(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	f := l.keys[key]
	if f == nil || now.Sub(f.first) > l.window {
		if len(l.keys) >= maxLimiterKeys {
			l.prune(now)
		}
		f = &failures{first: now}
		l.keys[key] = f
	}
	f.n++
	if f.n >= l.max {
		f.lockedUntil = now.Add(l.window)
	}
}

// reset forgets key's failures after a success.
func (l *limiter) reset(key string) {
	l.mu.Lock()
	delete(l.keys, key)
	l.mu.Unlock()
}

func (l *limiter) prune(now time.Time) {
	for k, f := range l.keys {
		if now.Sub(f.first) > l.window && !now.Before(f.lockedUntil) {
			delete(l.keys, k)
		}
	}
}
