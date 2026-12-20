package transfer

import (
	"context"
	"sync"
	"time"
)

// Limiter is a token bucket shared by all block uploads of a node.
type Limiter struct {
	mu     sync.Mutex
	rate   float64
	tokens float64
	last   time.Time
}

// NewLimiter returns nil (no limit) when bps <= 0.
func NewLimiter(bps int64) *Limiter {
	if bps <= 0 {
		return nil
	}
	return &Limiter{rate: float64(bps), last: time.Now()}
}

// Wait blocks until n bytes may be sent.
func (l *Limiter) Wait(ctx context.Context, n int) error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	now := time.Now()
	l.tokens += now.Sub(l.last).Seconds() * l.rate
	l.last = now
	if burst := l.rate / 10; l.tokens > burst {
		l.tokens = burst
	}
	l.tokens -= float64(n)
	var wait time.Duration
	if l.tokens < 0 {
		wait = time.Duration(-l.tokens / l.rate * float64(time.Second))
	}
	l.mu.Unlock()
	if wait <= 0 {
		return nil
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
