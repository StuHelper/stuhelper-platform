package policy

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestDescriptorValidationAndImmutableRegistry(t *testing.T) {
	reg := NewRegistry()
	d := EligibilityDescriptors()[0]
	for _, invalid := range []string{"null", "1.0", "0", "61", "true", "[5]"} {
		copy := d
		copy.Default = json.RawMessage(invalid)
		if err := reg.Register(copy); !errors.Is(err, ErrInvalid) {
			t.Errorf("accepted %s: %v", invalid, err)
		}
	}
	if err := reg.Register(d); err != nil {
		t.Fatal(err)
	}
	*d.Min = -5
	got, _ := reg.Lookup(d.Key)
	if *got.Min != 1 {
		t.Fatal("registry retained caller-owned memory")
	}
	if err := reg.Register(got); !errors.Is(err, ErrConflict) {
		t.Fatal("duplicate key:", err)
	}
}

type policyReader struct {
	Repository
	err error
}

func (r *policyReader) Effective(context.Context, Target) (Persisted, error) {
	return Persisted{}, r.err
}

func TestReadFallbackRequiresExplicitOptIn(t *testing.T) {
	repo := &policyReader{err: ErrNotFound}
	store := NewStore(NewPlatformRegistry(), repo, time.Minute)
	strict := Getter[int]{Store: store, Key: EligibilityCacheTTLKey}
	if v, err := strict.Get(t.Context(), ""); err != nil || v != 5 {
		t.Fatal(v, err)
	}
	repo.err = errors.New("synthetic outage")
	store.Invalidate(EligibilityCacheTTLKey)
	if _, err := strict.Get(t.Context(), ""); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
	display := strict
	display.UseLastKnown = true
	if v, err := display.Get(t.Context(), ""); err != nil || v != 5 {
		t.Fatal(v, err)
	}
}

type blockingPolicyRepo struct {
	Repository
	fn func(context.Context, Target) (Persisted, error)
}

func (r *blockingPolicyRepo) Effective(ctx context.Context, t Target) (Persisted, error) {
	return r.fn(ctx, t)
}

func TestStaleInFlightReadDoesNotOverwriteLastKnownFallback(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var phase int
	repo := &blockingPolicyRepo{}
	repo.fn = func(_ context.Context, t Target) (Persisted, error) {
		switch phase {
		case 0:
			phase = 1
			close(entered)
			<-release
			return Persisted{Target: t, Revision: Revision{Revision: 1, Value: json.RawMessage("5")}}, nil
		case 1:
			return Persisted{Target: t, Revision: Revision{Revision: 2, Value: json.RawMessage("7")}}, nil
		default:
			return Persisted{}, errors.New("synthetic outage")
		}
	}
	store := NewStore(NewPlatformRegistry(), repo, time.Minute)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = store.Read(t.Context(), EligibilityCacheTTLKey, "")
	}()
	<-entered
	store.Invalidate(EligibilityCacheTTLKey)
	if cur, err := store.Read(t.Context(), EligibilityCacheTTLKey, ""); err != nil || string(cur.Value) != "7" {
		t.Fatalf("fresh read got %+v err=%v", cur, err)
	}
	close(release)
	<-done

	phase = 2
	store.Invalidate(EligibilityCacheTTLKey)
	display := Getter[int]{Store: store, Key: EligibilityCacheTTLKey, UseLastKnown: true}
	if v, err := display.Get(t.Context(), ""); err != nil || v != 7 {
		t.Fatalf("stale in-flight read overwrote fallback: got %d err=%v", v, err)
	}
}

func TestNaturalTTLExpiryDoesNotLetOlderHitOverwriteLastKnown(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	phase := 0
	repo := &blockingPolicyRepo{fn: func(_ context.Context, t Target) (Persisted, error) {
		if phase == 0 {
			return Persisted{Target: t, Revision: Revision{Revision: 1, Value: json.RawMessage("5")}}, nil
		}
		return Persisted{}, errors.New("synthetic outage")
	}}
	store := NewStore(NewPlatformRegistry(), repo, 5*time.Second, func() time.Time { return now })
	if cur, err := store.Read(t.Context(), EligibilityCacheTTLKey, ""); err != nil || string(cur.Value) != "5" {
		t.Fatal(cur, err)
	}
	// Simulate a newer load having already updated last-known-good to 7 while an
	// earlier read serves the cached 5; a cache hit must never overwrite last.
	target := Target{Key: EligibilityCacheTTLKey}
	store.last.Add(target, Current{Key: EligibilityCacheTTLKey, Source: "global", Value: json.RawMessage("7"), Revision: 2})
	if cur, err := store.Read(t.Context(), EligibilityCacheTTLKey, ""); err != nil || string(cur.Value) != "5" {
		t.Fatalf("expected cached hit 5, got %+v err=%v", cur, err)
	}
	// Advance past natural TTL and fail repo; fallback must stay 7.
	phase = 1
	now = now.Add(6 * time.Second)
	display := Getter[int]{Store: store, Key: EligibilityCacheTTLKey, UseLastKnown: true}
	if v, err := display.Get(t.Context(), ""); err != nil || v != 7 {
		t.Fatalf("cache hit overwrote last-known-good fallback: got %d err=%v", v, err)
	}
}

func TestValidChangeMatchesAuditReasonConstraints(t *testing.T) {
	base := Change{Target: Target{Key: EligibilityCacheTTLKey}, Actor: "https://sso.example|admin", IdempotencyKey: "k1", Reason: "valid reason"}
	if !validChange(base) {
		t.Fatal("valid base change rejected")
	}
	for _, badReason := range []string{"line1\nline2", "tab\treason", "abc", strings.Repeat("中", 171)} {
		c := base
		c.Reason = badReason
		if validChange(c) {
			t.Fatalf("accepted invalid reason %q (bytes=%d)", badReason, len(badReason))
		}
	}
	c := base
	c.Reason = strings.Repeat("中", 170) // 510 bytes <= 512
	if !validChange(c) {
		t.Fatal("rejected 510-byte UTF-8 reason")
	}
}
