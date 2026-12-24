package nativehttp

import (
	"context"
	"sync"
	"time"
)

// limiter is a byte-rate token bucket. A rate of 0 means unlimited. The bucket holds at most one second of
// tokens, so a long idle period does not allow a burst above the configured rate.
type limiter struct {
	mu     sync.Mutex
	rate   int64
	tokens float64
	last   time.Time
}

func newLimiter(rate int64) *limiter {
	l := &limiter{}
	l.setRate(rate)
	return l
}

func (l *limiter) setRate(rate int64) {
	if rate < 0 {
		rate = 0
	}
	l.mu.Lock()
	l.rate = rate
	l.tokens = 0
	l.last = time.Now()
	l.mu.Unlock()
}

func (l *limiter) getRate() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.rate
}

// chunk is the largest read that keeps the rate smooth (about a tenth of a second of data).
func (l *limiter) chunk(max int) int {
	r := l.getRate()
	if r <= 0 {
		return max
	}
	c := int(r / 10)
	if c < 1024 {
		c = 1024
	}
	if c > max {
		c = max
	}
	return c
}

// wait blocks until n bytes may be transferred or ctx ends. waited reports whether the limit held the caller back.
func (l *limiter) wait(ctx context.Context, n int) (waited bool, err error) {
	for {
		l.mu.Lock()
		if l.rate <= 0 {
			l.mu.Unlock()
			return waited, nil
		}
		now := time.Now()
		l.tokens += now.Sub(l.last).Seconds() * float64(l.rate)
		l.last = now
		if max := float64(l.rate); l.tokens > max {
			l.tokens = max
		}
		need := float64(n)
		if need > float64(l.rate) {
			need = float64(l.rate) // a chunk larger than one second of tokens waits for a full bucket
		}
		if l.tokens >= need {
			l.tokens -= float64(n)
			l.mu.Unlock()
			return waited, nil
		}
		waited = true
		sleep := time.Duration((need - l.tokens) / float64(l.rate) * float64(time.Second))
		l.mu.Unlock()
		if sleep > 100*time.Millisecond {
			sleep = 100 * time.Millisecond
		}
		if sleep < time.Millisecond {
			sleep = time.Millisecond
		}
		t := time.NewTimer(sleep)
		select {
		case <-ctx.Done():
			t.Stop()
			return waited, ctx.Err()
		case <-t.C:
		}
	}
}
