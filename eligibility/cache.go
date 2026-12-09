package eligibility

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/StuHelper/stuhelper-platform/cache"
	"github.com/StuHelper/stuhelper-platform/policy"
)

// CachedRules caches successful effective rules and per-school rule matrices
// and invalidates both caches after local writes.
type CachedRules struct {
	Repo     Repository
	Now      func() time.Time
	Policies *policy.Store

	mu          sync.Mutex
	ttl         time.Duration
	maxEntries  int
	rules       *cache.ReadThroughCache[[2]string, Rule]
	schoolRules *cache.ReadThroughCache[string, Configuration]
}

func (c *CachedRules) caches(ctx context.Context) (*cache.ReadThroughCache[[2]string, Rule], *cache.ReadThroughCache[string, Configuration], error) {
	seconds, entries := policy.EligibilityCacheTTLSecondsDefault, policy.EligibilityCacheMaxEntriesDefault
	if c.Policies != nil {
		ttl := policy.Getter[int]{Store: c.Policies, Key: policy.EligibilityCacheTTLKey}
		capacity := policy.Getter[int]{Store: c.Policies, Key: policy.EligibilityCacheMaxEntriesKey}
		var err error
		seconds, err = ttl.Get(ctx, "")
		if err != nil {
			return nil, nil, errors.Join(ErrUnavailable, err)
		}
		entries, err = capacity.Get(ctx, "")
		if err != nil {
			return nil, nil, errors.Join(ErrUnavailable, err)
		}
	}
	ttl := time.Duration(seconds) * time.Second
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.rules == nil || c.schoolRules == nil || c.ttl != ttl || c.maxEntries != entries {
		c.rules = cache.New[[2]string, Rule](entries, ttl, c.Now)
		c.schoolRules = cache.New[string, Configuration](entries, ttl, c.Now)
		c.ttl, c.maxEntries = ttl, entries
	}
	return c.rules, c.schoolRules, nil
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

func copyConfiguration(cfg Configuration) Configuration {
	out := Configuration{
		Version: cfg.Version,
		School:  cfg.School,
		Rules:   make(map[string]Rule, len(cfg.Rules)),
	}
	for k, v := range cfg.Rules {
		out.Rules[k] = copyRule(v)
	}
	return out
}

func (c *CachedRules) Invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.rules != nil {
		c.rules.InvalidateAll()
	}
	if c.schoolRules != nil {
		c.schoolRules.InvalidateAll()
	}
}

func (c *CachedRules) Effective(ctx context.Context, action, school string) (Rule, error) {
	if err := ctx.Err(); err != nil {
		return Rule{}, err
	}
	if c.Repo == nil {
		return Rule{}, ErrUnavailable
	}
	rules, _, err := c.caches(ctx)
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
		_, schoolRules, err := c.caches(ctx)
		if err != nil {
			return Configuration{}, err
		}
		cfg, err := schoolRules.Get(ctx, school, func(ctx context.Context) (Configuration, error) {
			v, err := sr.SchoolRules(ctx, school)
			return copyConfiguration(v), err
		})
		if err != nil {
			return Configuration{}, err
		}
		return copyConfiguration(cfg), nil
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
