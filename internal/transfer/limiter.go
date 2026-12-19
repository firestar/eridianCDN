package transfer

import (
	"context"
	"io"
	"sync"
	"time"
)

// Limiter is a token bucket over bytes per second. A zero rate means
// unlimited. Safe for concurrent use; SetRate applies policy changes to
// transfers already running.
type Limiter struct {
	mu     sync.Mutex
	rate   float64 // bytes per second; 0 = unlimited
	burst  float64
	tokens float64
	last   time.Time
	now    func() time.Time
}

// NewLimiter returns a limiter for rate bytes per second (0 = unlimited).
func NewLimiter(rate uint64) *Limiter {
	l := &Limiter{now: time.Now}
	l.SetRate(rate)
	return l
}

func burstFor(rate float64) float64 { return max(64<<10, rate/10) }

// SetRate changes the rate; tokens already accumulated are capped at the
// new burst.
func (l *Limiter) SetRate(rate uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r := float64(rate)
	if r == l.rate {
		return
	}
	l.rate = r
	l.burst = burstFor(r)
	l.tokens = min(l.tokens, l.burst)
	l.last = l.now()
}

// Rate returns the configured rate (0 = unlimited).
func (l *Limiter) Rate() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return uint64(l.rate)
}

// reserve takes n tokens (going into debt) and returns how long the caller
// must wait before using them.
func (l *Limiter) reserve(n int) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.rate <= 0 {
		return 0
	}
	now := l.now()
	l.tokens = min(l.burst, l.tokens+now.Sub(l.last).Seconds()*l.rate)
	l.last = now
	l.tokens -= float64(n)
	if l.tokens >= 0 {
		return 0
	}
	return time.Duration(-l.tokens / l.rate * float64(time.Second))
}

// Wait blocks until n bytes may pass or ctx ends.
func (l *Limiter) Wait(ctx context.Context, n int) error {
	if l == nil {
		return nil
	}
	d := l.reserve(n)
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// step bounds the bytes passed per limiter wait, so limits stay smooth.
const step = 32 << 10

// limitedReader applies every limiter to bytes read from r.
type limitedReader struct {
	ctx context.Context
	r   io.Reader
	ls  []*Limiter
}

// LimitReader returns r throttled by every non-nil limiter in ls.
func LimitReader(ctx context.Context, r io.Reader, ls ...*Limiter) io.Reader {
	return &limitedReader{ctx: ctx, r: r, ls: ls}
}

func (lr *limitedReader) Read(p []byte) (int, error) {
	if len(p) > step {
		p = p[:step]
	}
	n, err := lr.r.Read(p)
	if n > 0 {
		for _, l := range lr.ls {
			if werr := l.Wait(lr.ctx, n); werr != nil {
				return n, werr
			}
		}
	}
	return n, err
}

// limitedWriter applies every limiter to bytes written to w.
type limitedWriter struct {
	ctx context.Context
	w   io.Writer
	ls  []*Limiter
}

func (lw *limitedWriter) Write(p []byte) (int, error) {
	total := 0
	for len(p) > 0 {
		n := min(len(p), step)
		for _, l := range lw.ls {
			if err := l.Wait(lw.ctx, n); err != nil {
				return total, err
			}
		}
		m, err := lw.w.Write(p[:n])
		total += m
		if err != nil {
			return total, err
		}
		p = p[n:]
	}
	return total, nil
}
