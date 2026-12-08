package eligibility

import (
	"context"
	"errors"

	"github.com/StuHelper/stuhelper-platform/cache"
	"github.com/StuHelper/stuhelper-platform/policy"
	"slices"
	"sync"
	"time"
)

// CachedRules caches successful effective rules and invalidates after local writes.
type CachedRules struct {
	Repo     Repository
	Now      func() time.Time
	Policies *policy.Store

	mu         sync.Mutex
	ttl        time.Duration
	maxEntries int
	rules      *cache.ReadThroughCache[[2]string, Rule]
}

func (c *CachedRules) ruleCache(ctx context.Context) (*cache.ReadThroughCache[[2]string, Rule], error) {
	seconds, entries := policy.EligibilityCacheTTLSecondsDefault, policy.EligibilityCacheMaxEntriesDefault
	if c.Policies != nil {
		ttl := policy.Getter[int]{Store: c.Policies, Key: policy.EligibilityCacheTTLKey}
		capacity := policy.Getter[int]{Store: c.Policies, Key: policy.EligibilityCacheMaxEntriesKey}
		var err error
		seconds, err = ttl.Get(ctx, "")
		if err != nil {
			return nil, errors.Join(ErrUnavailable, err)
		}
		entries, err = capacity.Get(ctx, "")
		if err != nil {
			return nil, errors.Join(ErrUnavailable, err)
		}
	}
	ttl := time.Duration(seconds) * time.Second
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.rules == nil || c.ttl != ttl || c.maxEntries != entries {
		c.rules = cache.New[[2]string, Rule](entries, ttl, c.Now)
		c.ttl, c.maxEntries = ttl, entries
	}
	return c.rules, nil
}

func copyRule(r Rule) Rule {
	r.Conditions = append([]Condition{}, r.Conditions...)
	if r.GlobalConditions != nil {
		r.GlobalConditions = slices.Clone(r.GlobalConditions)
	}
	if r.SupportedConditions != nil {
		r.SupportedConditions = slices.Clone(r.SupportedConditions)
	}
	return r
}

func (c *CachedRules) Invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.rules != nil {
		c.rules.InvalidateAll()
	}
}

func (c *CachedRules) Effective(ctx context.Context, action, school string) (Rule, error) {
	if err := ctx.Err(); err != nil {
		return Rule{}, err
	}
	if c.Repo == nil {
		return Rule{}, ErrUnavailable
	}
	rules, err := c.ruleCache(ctx)
	if err != nil {
		return Rule{}, err
	}
	rule, err := rules.Get(ctx, [2]string{action, school}, func(ctx context.Context) (Rule, error) {
		v, err := c.Repo.Effective(ctx, action, school)
		return copyRule(v), err
	})
	if err != nil {
		return Rule{}, err
	}
	return copyRule(rule), nil
}

func (c *CachedRules) SchoolRules(ctx context.Context, school string) (Configuration, error) {
	if err := ctx.Err(); err != nil {
		return Configuration{}, err
	}
	if c.Repo == nil {
		return Configuration{}, ErrUnavailable
	}
	if sr, ok := c.Repo.(SchoolRepository); ok {
		return sr.SchoolRules(ctx, school)
	}
	out := Configuration{School: school, Rules: map[string]Rule{}}
	for _, action := range Actions() {
		r, err := c.Effective(ctx, action, school)
		if err != nil {
			return Configuration{}, err
		}
		out.Version = r.Version
		out.Rules[action] = r
	}
	return out, nil
}

func (c *CachedRules) Apply(ctx context.Context, in Update) (Rule, error) {
	defer c.Invalidate()
	if c.Repo == nil {
		return Rule{}, ErrUnavailable
	}
	return c.Repo.Apply(ctx, in)
}

func (c *CachedRules) Reset(ctx context.Context, in ResetUpdate) (Rule, error) {
	defer c.Invalidate()
	if c.Repo == nil {
		return Rule{}, ErrUnavailable
	}
	rr, ok := c.Repo.(ResetRepository)
	if !ok {
		return Rule{}, ErrUnavailable
	}
	return rr.Reset(ctx, in)
}
