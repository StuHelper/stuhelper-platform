package ratelimit

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestLimiterPanicsOnNonPositiveConfig(t *testing.T) {
	cases := [][3]int{
		{0, 1, 1},
		{-1, 1, 1},
		{1, 0, 1},
		{1, -1, 1},
		{1, 1, 0},
		{1, 1, -1},
	}
	for _, tc := range cases {
		func() {
			defer func() {
				if recover() == nil {
					t.Fatalf("expected panic for %v", tc)
				}
			}()
			New[string](tc[0], tc[1], time.Duration(tc[2])*time.Second)
		}()
	}
}

func TestLimiterBurstRefillSaturationEvictionAndMonotonicClock(t *testing.T) {
	l := New[string](2, 2, 10*time.Second)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	if !l.AllowAt(now, "a") || !l.AllowAt(now, "a") || l.AllowAt(now, "a") {
		t.Fatal("expected burst of 2 for key a")
	}
	if !l.AllowAt(now, "b") {
		t.Fatal("expected key b to fit within capacity 2")
	}
	if l.AllowAt(now, "c") {
		t.Fatal("saturated limiter must reject unseen key c")
	}

	// Backward clock sample must clamp to l.last rather than breaking refill math.
	if l.AllowAt(now.Add(-5*time.Second), "a") {
		t.Fatal("backward clock must not grant extra tokens")
	}

	// Half window refills 1 token for key a without evicting active key b.
	half := now.Add(5 * time.Second)
	if !l.AllowAt(half, "a") || l.AllowAt(half, "a") {
		t.Fatal("expected 1 refilled token at half window")
	}

	// After full window since b's last use, b is cold and can be reclaimed for c.
	afterB := now.Add(10 * time.Second)
	if !l.AllowAt(afterB, "c") {
		t.Fatal("expected cold bucket b to be evicted for key c")
	}
}

func TestLimiterConcurrentSafety(t *testing.T) {
	l := New[string](32, 5, time.Second)
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			key := fmt.Sprintf("k-%d", g)
			for range 20 {
				l.Allow(key)
			}
		})
	}
	wg.Wait()
}
