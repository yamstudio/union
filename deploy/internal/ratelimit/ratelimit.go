// Package ratelimit is a small token bucket keyed by string, with a bounded key table.
package ratelimit

import (
	"sync"
	"time"
)

type bucket struct {
	tokens float64
	last   time.Time
}

// Limiter allows Burst events at once and Rate per second after that, per key.
type Limiter struct {
	Rate    float64
	Burst   float64
	MaxKeys int
	Now     func() time.Time

	mu sync.Mutex
	m  map[string]*bucket
}

// Allow consumes one token for key if available.
func (l *Limiter) Allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now
	if l.Now != nil {
		now = l.Now
	}
	t := now()
	if l.m == nil {
		l.m = map[string]*bucket{}
	}
	b, ok := l.m[key]
	if !ok {
		if l.MaxKeys > 0 && len(l.m) >= l.MaxKeys {
			// Evict buckets that have refilled: they carry no information.
			for k, v := range l.m {
				if v.tokens+t.Sub(v.last).Seconds()*l.Rate >= l.Burst {
					delete(l.m, k)
				}
			}
			if len(l.m) >= l.MaxKeys {
				return false // table full of active keys: refuse rather than grow
			}
		}
		b = &bucket{tokens: l.Burst, last: t}
		l.m[key] = b
	}
	b.tokens += t.Sub(b.last).Seconds() * l.Rate
	if b.tokens > l.Burst {
		b.tokens = l.Burst
	}
	b.last = t
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}
