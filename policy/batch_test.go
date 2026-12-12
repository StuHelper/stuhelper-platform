package policy

import (
	"context"
	"testing"
	"time"
)

type delayedPolicyBatch struct {
	Repository
	started, release chan struct{}
}

func (r *delayedPolicyBatch) EffectiveBatch(ctx context.Context, school string, keys []string) (map[string]Persisted, error) {
	old := Persisted{Target: Target{Key: EligibilityCacheTTLKey}, Revision: Revision{Value: []byte("4"), Revision: 1}}
	close(r.started)
	<-r.release
	return map[string]Persisted{EligibilityCacheTTLKey: old}, nil
}
func (r *delayedPolicyBatch) Effective(ctx context.Context, k Target) (Persisted, error) {
	return Persisted{Target: k, Revision: Revision{Value: []byte("6"), Revision: 2}}, nil
}
func TestLateBatchCannotRestoreInvalidatedPolicy(t *testing.T) {
	r := &delayedPolicyBatch{started: make(chan struct{}), release: make(chan struct{})}
	s := NewStore(NewPlatformRegistry(), r, time.Minute)
	done := make(chan error, 1)
	go func() { _, e := s.List(t.Context(), ""); done <- e }()
	<-r.started
	s.Invalidate(EligibilityCacheTTLKey)
	read := func() int64 {
		v, e := s.Read(t.Context(), EligibilityCacheTTLKey, "")
		if e != nil {
			t.Fatal(e)
		}
		return v.Revision
	}
	a := read()
	close(r.release)
	if e := <-done; e != nil {
		t.Fatal(e)
	}
	b := read()
	t.Logf("read revision after invalidate=%d after earlier List returns=%d", a, b)
	if a != 2 || b != 2 {
		t.Error("revision went backwards")
	}
}
