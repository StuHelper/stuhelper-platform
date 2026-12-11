// Package cache provides bounded, coalesced read-through caches.
package cache

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/golang-lru/v2/expirable"
	"golang.org/x/sync/singleflight"
)

type loadResult[V any] struct {
	value      V
	panicValue any
}

type entry[V any] struct {
	value V
	until time.Time
}

// ReadThroughCache caches successful loads. Callers are responsible for copying
// mutable values. A key invalidated during a load can start a new load immediately.
type ReadThroughCache[K comparable, V any] struct {
	mu      sync.Mutex
	entries *expirable.LRU[K, entry[V]]
	loads   map[K]string
	flights singleflight.Group
	nextID  uint64
	ttl     time.Duration
	now     func() time.Time
	onStore func(K, V)
}

// SetOnStore registers a callback invoked under the cache lock whenever a
// non-invalidated load is committed into the cache.
func (c *ReadThroughCache[K, V]) SetOnStore(fn func(K, V)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onStore = fn
}

// Seed populates key when no load is currently in flight for it.
func (c *ReadThroughCache[K, V]) Seed(key K, value V) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, loading := c.loads[key]; loading {
		return
	}
	c.entries.Add(key, entry[V]{value, c.now().Add(c.ttl)})
	if c.onStore != nil {
		c.onStore(key, value)
	}
}

// New constructs a cache with positive capacity and TTL. The optional clock
// applies to both expiry and cache hits.
func New[K comparable, V any](maxEntries int, ttl time.Duration, clock ...func() time.Time) *ReadThroughCache[K, V] {
	if maxEntries <= 0 || ttl <= 0 {
		panic("cache capacity and TTL must be positive")
	}
	now := time.Now
	if len(clock) > 0 && clock[0] != nil {
		now = clock[0]
	}
	return &ReadThroughCache[K, V]{
		// Check expiry with the supplied clock so temporary caches do not each
		// spawn a permanent cleanup goroutine.
		entries: expirable.NewLRU[K, entry[V]](maxEntries, nil, 0),
		loads:   make(map[K]string),
		ttl:     ttl,
		now:     now,
	}
}

func (c *ReadThroughCache[K, V]) Get(ctx context.Context, key K, loader func(context.Context) (V, error)) (V, error) {
	var zero V
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	c.mu.Lock()
	if cached, ok := c.entries.Get(key); ok && c.now().Before(cached.until) {
		c.mu.Unlock()
		return cached.value, nil
	}
	id, ok := c.loads[key]
	if !ok {
		c.nextID++
		id = strconv.FormatUint(c.nextID, 10)
		c.loads[key] = id
	}
	const maxLoadTimeout = 30 * time.Second
	result := c.flights.DoChan(id, func() (result any, err error) {
		var v V
		flightCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), maxLoadTimeout)
		defer cancel()
		defer func() {
			p := recover()
			c.mu.Lock()
			defer c.mu.Unlock()
			if c.loads[key] == id {
				delete(c.loads, key)
				if p == nil && err == nil {
					c.entries.Add(key, entry[V]{v, c.now().Add(c.ttl)})
					if c.onStore != nil {
						c.onStore(key, v)
					}
				}
			}
			result = loadResult[V]{value: v, panicValue: p}
		}()
		v, err = loader(flightCtx)
		return
	})
	c.mu.Unlock()

	select {
	case <-ctx.Done():
		return zero, ctx.Err()
	case loaded := <-result:
		if loaded.Err != nil {
			return zero, loaded.Err
		}
		out := loaded.Val.(loadResult[V])
		if out.panicValue != nil {
			panic(out.panicValue)
		}
		return out.value, ctx.Err()
	}
}

func (c *ReadThroughCache[K, V]) Invalidate(key K) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries.Remove(key)
	delete(c.loads, key)
}

// InvalidateFunc removes matching cached values and detaches matching loads.
func (c *ReadThroughCache[K, V]) InvalidateFunc(pred func(K) bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, key := range c.entries.Keys() {
		if pred(key) {
			c.entries.Remove(key)
		}
	}
	for key := range c.loads {
		if pred(key) {
			delete(c.loads, key)
		}
	}
}

// InvalidatePrefix removes keys with a matching prefix in the supplied projection.
func (c *ReadThroughCache[K, V]) InvalidatePrefix(prefix string, name func(K) string) {
	c.InvalidateFunc(func(key K) bool { return strings.HasPrefix(name(key), prefix) })
}

func (c *ReadThroughCache[K, V]) InvalidateAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries.Purge()
	clear(c.loads)
}
