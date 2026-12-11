// Package ratelimit provides bounded per-key token buckets.
package ratelimit

import (
	"sync"
	"time"

	"github.com/hashicorp/golang-lru/v2/expirable"
	"golang.org/x/time/rate"
)

type bucket struct {
	tokens *rate.Limiter
	until  time.Time
}

type Limiter[K comparable] struct {
	mu         sync.Mutex
	buckets    *expirable.LRU[K, bucket]
	maxEntries int
	burst      int
	window     time.Duration
	last       time.Time
}

// New creates a limiter with an initial per-key burst and full-window refill.
// Saturation rejects new keys until a cold bucket can be reclaimed.
func New[K comparable](maxEntries, burst int, window time.Duration) *Limiter[K] {
	if maxEntries <= 0 || burst <= 0 || window <= 0 {
		panic("rate limit capacity, burst and window must be positive")
	}
	return &Limiter[K]{buckets: expirable.NewLRU[K, bucket](maxEntries, nil, 0), maxEntries: maxEntries, burst: burst, window: window}
}

func (l *Limiter[K]) Allow(key K) bool { return l.AllowAt(time.Now(), key) }

// Blocked reports whether key currently has no available tokens without consuming one.
func (l *Limiter[K]) Blocked(key K) bool { return l.BlockedAt(time.Now(), key) }

// BlockedAt reports whether key is exhausted at now without consuming a token.
func (l *Limiter[K]) BlockedAt(now time.Time, key K) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Before(l.last) {
		now = l.last
	}
	b, ok := l.buckets.Peek(key)
	if !ok || !now.Before(b.until) {
		return false
	}
	return b.tokens.TokensAt(now) < 1
}

// AllowAt uses the supplied clock for both the bucket and its idle lifetime.
func (l *Limiter[K]) AllowAt(now time.Time, key K) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Before(l.last) {
		now = l.last
	}
	l.last = now
	if _, oldest, ok := l.buckets.GetOldest(); ok && !now.Before(oldest.until) {
		l.buckets.RemoveOldest()
	}
	b, ok := l.buckets.Get(key)
	if ok && !now.Before(b.until) {
		l.buckets.Remove(key)
		ok = false
	}
	if !ok {
		for reclaimed := 0; l.buckets.Len() >= l.maxEntries && reclaimed < 32; reclaimed++ {
			_, oldest, hasOldest := l.buckets.GetOldest()
			if !hasOldest || now.Before(oldest.until) {
				break
			}
			l.buckets.RemoveOldest()
		}
		if l.buckets.Len() >= l.maxEntries {
			return false
		}
		b.tokens = rate.NewLimiter(rate.Limit(float64(l.burst)/l.window.Seconds()), l.burst)
	}
	b.until = now.Add(l.window)
	l.buckets.Add(key, b)
	return b.tokens.AllowN(now, 1)
}
