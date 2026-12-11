package policy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/StuHelper/stuhelper-platform/cache"
	"github.com/hashicorp/golang-lru/v2/expirable"
)

type Current struct {
	Key, SchoolID, Source string
	Value                 json.RawMessage
	Revision              int64
}

type Revision struct {
	Revision             int64
	Value, PreviousValue json.RawMessage
	UpdatedBy, Reason    string
	UpdatedAt            time.Time
}

type Target struct{ Key, SchoolID string }

type Persisted struct {
	Target
	Revision
}

type Repository interface {
	Effective(context.Context, Target) (Persisted, error)
	History(context.Context, Target, int64, int) ([]Revision, error)
	Transact(context.Context, func(Transaction) error) error
	// Listen invokes change with an empty key after connecting, then once per notification.
	Listen(context.Context, func(key string)) error
}

// BatchEffectiveRepository is an optional extension allowing Store.List to
// preload all effective policies for a scope in a single database round trip.
type BatchEffectiveRepository interface {
	EffectiveBatch(ctx context.Context, school string, keys []string) (map[string]Persisted, error)
}

type Transaction interface {
	Lock(context.Context, string, string, string) error
	Request(context.Context, string, string) (string, Current, error)
	Effective(context.Context, Target) (Persisted, error)
	Revision(context.Context, Target, int64) (Revision, error)
	Save(context.Context, Target, Revision, MutationRecord) error
}

type MutationRecord struct {
	Actor, IdempotencyKey, Digest, Action, Module string
	Result                                        Current
}

type Store struct {
	registry *Registry
	repo     Repository
	cached   *cache.ReadThroughCache[Target, Current]
	last     *expirable.LRU[Target, Current]
}

// NewStore defaults to a 5-second read-through cache. Call RunInvalidation for
// cross-process invalidation, using the host's lifetime context.
func NewStore(registry *Registry, repo Repository, ttl time.Duration, clock ...func() time.Time) *Store {
	if ttl <= 0 {
		ttl = 5 * time.Second
	}
	const capacity = 4096
	cached := cache.New[Target, Current](capacity, ttl, clock...)
	last := expirable.NewLRU[Target, Current](capacity, nil, 0)
	cached.SetOnStore(func(t Target, v Current) {
		last.Add(t, v)
	})
	return &Store{registry: registry, repo: repo, cached: cached, last: last}
}

func (s *Store) Descriptors() []Descriptor { return s.registry.Descriptors() }

func (s *Store) Lookup(key string) (Descriptor, bool) { return s.registry.Lookup(key) }

func (s *Store) descriptor(target Target) (Descriptor, error) {
	if !keyPattern.MatchString(target.Key) || len(target.Key) > 128 || (target.SchoolID != "" && !ValidSchool(target.SchoolID)) {
		return Descriptor{}, ErrInvalid
	}
	d, ok := s.registry.Lookup(target.Key)
	if !ok {
		return Descriptor{}, ErrNotFound
	}
	return d, nil
}

type effectiveReader interface {
	Effective(context.Context, Target) (Persisted, error)
}

func effective(ctx context.Context, r effectiveReader, target Target, d Descriptor) (Current, error) {
	v, err := r.Effective(ctx, target)
	if errors.Is(err, ErrNotFound) {
		return Current{Key: target.Key, SchoolID: target.SchoolID, Source: "default", Value: d.Default}, nil
	}
	if err != nil {
		return Current{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	value, err := d.normalize(v.Value)
	if err != nil {
		return Current{}, ErrUnavailable
	}
	revision, source := v.Revision.Revision, "global"
	if v.SchoolID != "" {
		source = "school"
	}
	if v.SchoolID != target.SchoolID {
		revision = 0
	}
	return Current{Key: target.Key, SchoolID: target.SchoolID, Value: value, Revision: revision, Source: source}, nil
}

func (s *Store) Read(ctx context.Context, key, school string) (Current, error) {
	return s.read(ctx, Target{key, school}, false)
}

func (s *Store) read(ctx context.Context, target Target, useLast bool) (Current, error) {
	d, err := s.descriptor(target)
	if err != nil {
		return Current{}, err
	}
	if d.Scope == Global {
		target.SchoolID = ""
	}
	if s.repo == nil {
		return Current{}, ErrUnavailable
	}
	v, err := s.cached.Get(ctx, target, func(ctx context.Context) (Current, error) {
		return effective(ctx, s.repo, target, d)
	})
	if err != nil && useLast && errors.Is(err, ErrUnavailable) && ctx.Err() == nil {
		if known, ok := s.last.Get(target); ok {
			v, err = known, nil
		}
	}
	v.Value = bytes.Clone(v.Value)
	return v, err
}

// Getter provides typed reads. UseLastKnown is for display settings that can
// tolerate a database outage. Admission and quota callers use the zero value.
type Getter[T any] struct {
	Store        *Store
	Key          string
	UseLastKnown bool
}

func (g Getter[T]) Get(ctx context.Context, school string) (T, error) {
	var value T
	if g.Store == nil {
		return value, ErrUnavailable
	}
	current, err := g.Store.read(ctx, Target{g.Key, school}, g.UseLastKnown)
	if err != nil {
		return value, err
	}
	err = json.Unmarshal(current.Value, &value)
	return value, err
}

func currentFromPersisted(target Target, d Descriptor, v Persisted, found bool) (Current, error) {
	if !found {
		return Current{Key: target.Key, SchoolID: target.SchoolID, Source: "default", Value: d.Default}, nil
	}
	value, err := d.normalize(v.Value)
	if err != nil {
		return Current{}, ErrUnavailable
	}
	revision, source := v.Revision.Revision, "global"
	if v.SchoolID != "" {
		source = "school"
	}
	if v.SchoolID != target.SchoolID {
		revision = 0
	}
	return Current{Key: target.Key, SchoolID: target.SchoolID, Value: value, Revision: revision, Source: source}, nil
}

// List returns current values. A school list includes only settings that are
// applicable to that school scope, including inherited global values.
func (s *Store) List(ctx context.Context, school string) ([]Current, error) {
	if school != "" && !ValidSchool(school) {
		return nil, ErrInvalid
	}
	descriptors := make([]Descriptor, 0)
	for _, d := range s.Descriptors() {
		if school != "" && d.Scope == Global {
			continue
		}
		descriptors = append(descriptors, d)
	}
	if batchRepo, ok := s.repo.(BatchEffectiveRepository); ok && len(descriptors) > 0 {
		keys := make([]string, len(descriptors))
		for i, d := range descriptors {
			keys[i] = d.Key
		}
		rows, err := batchRepo.EffectiveBatch(ctx, school, keys)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
		}
		out := make([]Current, 0, len(descriptors))
		for _, d := range descriptors {
			target := Target{Key: d.Key, SchoolID: school}
			if d.Scope == Global {
				target.SchoolID = ""
			}
			persisted, found := rows[d.Key]
			v, err := currentFromPersisted(target, d, persisted, found)
			if err != nil {
				return nil, err
			}
			s.cached.Seed(target, v)
			v.Value = bytes.Clone(v.Value)
			out = append(out, v)
		}
		return out, nil
	}
	out := make([]Current, 0, len(descriptors))
	for _, d := range descriptors {
		v, err := s.Read(ctx, d.Key, school)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func (s *Store) History(ctx context.Context, target Target, before int64, limit int) ([]Revision, error) {
	if _, err := s.writeDescriptor(target); err != nil {
		return nil, err
	}
	if before < 0 || before > maxRevision || limit < 1 || limit > 100 {
		return nil, ErrInvalid
	}
	if s.repo == nil {
		return nil, ErrUnavailable
	}
	return s.repo.History(ctx, target, before, limit)
}

func (s *Store) Invalidate(key string) {
	if key == "" {
		s.cached.InvalidateAll()
		return
	}
	s.cached.InvalidateFunc(func(t Target) bool { return t.Key == key })
}

func (s *Store) RunInvalidation(ctx context.Context) error {
	if s.repo == nil {
		return ErrUnavailable
	}
	for ctx.Err() == nil {
		_ = s.repo.Listen(ctx, s.Invalidate)
		s.Invalidate("")
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
		timer.Stop()
	}
	return ctx.Err()
}
