package transport

import (
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/StuHelper/stuhelper-platform/ratelimit"
)

// NormalizeSourceAddr collapses IPv6 addresses to their /64 prefix and unmaps
// IPv4-in-IPv6 addresses so per-source rate limiters cannot be trivially
// saturated by rotating host bits within a single /64 allocation.
func NormalizeSourceAddr(addr netip.Addr) string {
	if !addr.IsValid() {
		return "unknown"
	}
	addr = addr.WithZone("").Unmap()
	if addr.Is6() {
		return netip.PrefixFrom(addr, 64).Masked().String()
	}
	return addr.String()
}

// NormalizeSourceIP parses a raw IP string and normalizes it with NormalizeSourceAddr.
func NormalizeSourceIP(raw string) string {
	addr, err := netip.ParseAddr(strings.TrimSpace(raw))
	if err != nil || addr.Zone() != "" {
		return "unknown"
	}
	return NormalizeSourceAddr(addr)
}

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
