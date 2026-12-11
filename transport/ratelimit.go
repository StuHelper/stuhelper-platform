package transport

import (
	"sync"
	"time"

	"github.com/StuHelper/stuhelper-platform/ratelimit"
)

// SourceLimiter bounds anonymous reads per source using a token bucket.
// Configure the exported fields before first use.
type SourceLimiter struct {
	once       sync.Once
	buckets    *ratelimit.Limiter[string]
	Now        func() time.Time
	Limit      int
	Window     time.Duration
	MaxEntries int
}

func (l *SourceLimiter) init() {
	l.once.Do(func() {
		limit, window, capacity := l.Limit, l.Window, l.MaxEntries
		if limit <= 0 {
			limit = 60
		}
		if window <= 0 {
			window = time.Minute
		}
		if capacity <= 0 {
			capacity = 4096
		}
		l.buckets = ratelimit.New[string](capacity, limit, window)
	})
}

func (l *SourceLimiter) Allow(source string) bool {
	l.init()
	if l.Now != nil {
		return l.buckets.AllowAt(l.Now(), source)
	}
	return l.buckets.Allow(source)
}

// Blocked reports whether source has exhausted its bucket without consuming a token.
func (l *SourceLimiter) Blocked(source string) bool {
	l.init()
	if l.Now != nil {
		return l.buckets.BlockedAt(l.Now(), source)
	}
	return l.buckets.Blocked(source)
}
