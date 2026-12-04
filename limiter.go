package pipelines

import (
	"context"
	"sync"
	"time"
)

// limiter is a token bucket shared by a stage's workers. Each wait takes a
// token, waiting for one if none is left, so the stage starts at most rate
// actions a second on average, with bursts of up to burst.
type limiter struct {
	mu     sync.Mutex
	rate   float64 // tokens per second
	burst  float64
	tokens float64
	last   time.Time
}

func newLimiter(rate float64, burst int) *limiter {
	return &limiter{rate: rate, burst: float64(burst), tokens: float64(burst), last: time.Now()}
}

// wait takes a token, waiting until one is available. It returns the
// context's cause if ctx is cancelled first, and gives the token back.
func (l *limiter) wait(ctx context.Context) error {
	l.mu.Lock()

	now := time.Now()
	l.tokens = min(l.burst, l.tokens+now.Sub(l.last).Seconds()*l.rate)
	l.last = now
	l.tokens-- // reserve a token, borrowing from the future if need be

	var delay time.Duration
	if l.tokens < 0 {
		delay = time.Duration(-l.tokens / l.rate * float64(time.Second))
	}

	l.mu.Unlock()

	if delay <= 0 {
		return nil
	}

	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		l.mu.Lock()
		l.tokens++
		l.mu.Unlock()

		return context.Cause(ctx)
	}
}
