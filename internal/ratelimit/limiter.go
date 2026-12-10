// Per-key token-bucket rate limiting (ADR-007): server-side protection
// for the WS endpoint and, later, the admin login. Honest, in-memory,
// single-process — the deployment is one server with one owner.
package ratelimit

import (
	"sync"
	"time"
)

// bucket is one key's tokens: burst depth refilled at rate per minute.
type bucket struct {
	tokens float64
	last   time.Time
}

// Limiter is a mutex-guarded map of token buckets keyed by string
// (remote IP, controller id, ...).
type Limiter struct {
	mu      sync.Mutex
	buckets map[string]*bucket
	perMin  float64
	burst   float64
	now     func() time.Time
}

// New returns a limiter allowing perMin events per minute with burst
// depth. now is injectable for tests (nil = time.Now).
func New(perMin, burst int, now func() time.Time) *Limiter {
	if now == nil {
		now = time.Now
	}
	return &Limiter{
		buckets: make(map[string]*bucket),
		perMin:  float64(perMin),
		burst:   float64(burst),
		now:     now,
	}
}

// Allow consumes one token for key, refilling the bucket first.
func (l *Limiter) Allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	b, ok := l.buckets[key]
	if !ok {
		b = &bucket{tokens: l.burst, last: now}
		l.buckets[key] = b
	}
	// Refill: tokens accrue at perMin per minute since last touch.
	elapsed := now.Sub(b.last).Minutes()
	b.tokens = min(l.burst, b.tokens+elapsed*l.perMin)
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// Prune drops buckets idle longer than ttl, bounding memory under
// address churn. Returns the number of entries removed.
func (l *Limiter) Prune(ttl time.Duration) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	cutoff := l.now().Add(-ttl)
	removed := 0
	for k, b := range l.buckets {
		if b.last.Before(cutoff) {
			delete(l.buckets, k)
			removed++
		}
	}
	return removed
}

// Len reports the number of tracked keys (tests).
func (l *Limiter) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.buckets)
}
