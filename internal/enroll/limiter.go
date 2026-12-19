package enroll

import (
	"strconv"
	"sync"
	"time"
)

// ipLimiter blocks a client address after max failed enrollments inside
// window, for window. In memory only; a restart clears it.
type ipLimiter struct {
	mu     sync.Mutex
	now    func() time.Time
	max    int
	window time.Duration
	keys   map[string]*ipFailures
}

type ipFailures struct {
	n           int
	first       time.Time
	lockedUntil time.Time
}

const maxLimiterKeys = 100_000

func newIPLimiter(now func() time.Time, max int, window time.Duration) *ipLimiter {
	return &ipLimiter{now: now, max: max, window: window, keys: map[string]*ipFailures{}}
}

func (l *ipLimiter) blocked(key string) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	if f := l.keys[key]; f != nil {
		if d := f.lockedUntil.Sub(l.now()); d > 0 {
			return d
		}
	}
	return 0
}

func (l *ipLimiter) fail(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	f := l.keys[key]
	if f == nil || now.Sub(f.first) > l.window {
		if len(l.keys) >= maxLimiterKeys {
			for k, old := range l.keys {
				if now.Sub(old.first) > l.window && !now.Before(old.lockedUntil) {
					delete(l.keys, k)
				}
			}
		}
		f = &ipFailures{first: now}
		l.keys[key] = f
	}
	f.n++
	if f.n >= l.max {
		f.lockedUntil = now.Add(l.window)
	}
}

func retryAfter(d time.Duration) string {
	return strconv.Itoa(int(d.Round(time.Second)/time.Second) + 1)
}
