package ratelimit

import (
	"strconv"
	"testing"
	"time"
)

func TestBlockedAtNeverRejectsUnseenKeyAndAllowAtReclaimsExpiredBuckets(t *testing.T) {
	lim := New[string](4, 2, time.Minute)
	base := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 4; i++ {
		if !lim.AllowAt(base, "src-"+strconv.Itoa(i)) {
			t.Fatalf("expected initial src-%d allowed", i)
		}
	}
	// Saturated table must not report unseen legitimate keys as Blocked.
	if lim.BlockedAt(base, "legit-worker") {
		t.Fatal("BlockedAt must not reject unseen keys when table is saturated")
	}
	// After window expires, bounded reclamation must admit a new key immediately.
	after := base.Add(2 * time.Minute)
	if !lim.AllowAt(after, "fresh-key") {
		t.Fatal("expected AllowAt to reclaim expired buckets and admit fresh-key")
	}
}
