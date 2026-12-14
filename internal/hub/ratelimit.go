package hub

import (
	"sync"
	"time"
)

// tokenBucket refills at `qps` tokens per second with capacity `qps`.
type tokenBucket struct {
	tokens float64
	last   time.Time
}

type rateLimiter struct {
	mu      sync.Mutex
	buckets map[string]*tokenBucket
}

func newRateLimiter() *rateLimiter {
	return &rateLimiter{buckets: make(map[string]*tokenBucket)}
}

// Allow consumes one token for key. limit<=0 means unlimited.
func (l *rateLimiter) Allow(key string, limit int) bool {
	if limit <= 0 {
		return true
	}
	cap := float64(limit)
	return l.AllowRate(key, cap, cap)
}

// AllowRate consumes one token using an explicit bucket capacity and per-second refill rate.
func (l *rateLimiter) AllowRate(key string, capacity, refillPerSec float64) bool {
	if capacity <= 0 || refillPerSec <= 0 {
		return true
	}
	now := time.Now()

	l.mu.Lock()
	defer l.mu.Unlock()

	b, ok := l.buckets[key]
	if !ok {
		b = &tokenBucket{tokens: capacity, last: now}
		l.buckets[key] = b
	}
	elapsed := now.Sub(b.last).Seconds()
	if elapsed > 0 {
		b.tokens += elapsed * refillPerSec
		if b.tokens > capacity {
			b.tokens = capacity
		}
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}
