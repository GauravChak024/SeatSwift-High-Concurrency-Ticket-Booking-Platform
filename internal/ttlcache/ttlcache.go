// Package ttlcache is a bounded in-process cache for short-lived values.
package ttlcache

import (
	"hash/maphash"
	"sync"
	"time"
)

// Splitting the map spreads lock contention: callers only wait for others whose
// key landed in the same shard.
const shardCount = 32

type Cache[K comparable, V any] struct {
	ttl         time.Duration
	maxPerShard int
	seed        maphash.Seed
	shards      [shardCount]shard[K, V]
}

type shard[K comparable, V any] struct {
	mu      sync.RWMutex
	entries map[K]entry[V]
}

type entry[V any] struct {
	value   V
	expires time.Time
}

// New returns a cache whose entries live for ttl. It holds about maxEntries.
func New[K comparable, V any](ttl time.Duration, maxEntries int) *Cache[K, V] {
	c := &Cache[K, V]{
		ttl:         ttl,
		maxPerShard: max(1, maxEntries/shardCount),
		seed:        maphash.MakeSeed(),
	}
	for i := range c.shards {
		c.shards[i].entries = map[K]entry[V]{}
	}
	return c
}

func (c *Cache[K, V]) shard(key K) *shard[K, V] {
	return &c.shards[maphash.Comparable(c.seed, key)%shardCount]
}

func (c *Cache[K, V]) Get(key K) (V, bool) {
	s := c.shard(key)
	s.mu.RLock()
	e, ok := s.entries[key]
	s.mu.RUnlock()

	if !ok || !time.Now().Before(e.expires) {
		var zero V
		return zero, false
	}
	return e.value, true
}

func (c *Cache[K, V]) Set(key K, value V) {
	s := c.shard(key)
	now := time.Now()

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.entries[key]; !exists && len(s.entries) >= c.maxPerShard {
		s.makeRoom(now, c.maxPerShard)
	}
	s.entries[key] = entry[V]{value, now.Add(c.ttl)}
}

// makeRoom drops expired entries, then arbitrary ones if that wasn't enough.
// Values live for seconds, so tracking recency wouldn't pay for itself.
func (s *shard[K, V]) makeRoom(now time.Time, limit int) {
	for key, e := range s.entries {
		if !now.Before(e.expires) {
			delete(s.entries, key)
		}
	}
	for key := range s.entries {
		if len(s.entries) < limit {
			return
		}
		delete(s.entries, key)
	}
}

func (c *Cache[K, V]) Delete(key K) {
	s := c.shard(key)
	s.mu.Lock()
	delete(s.entries, key)
	s.mu.Unlock()
}

func (c *Cache[K, V]) Len() (n int) {
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.RLock()
		n += len(s.entries)
		s.mu.RUnlock()
	}
	return n
}
