package ghapi

import (
	"container/list"
	"context"
	"crypto/sha256"
	"strings"
	"sync"
	"time"
)

// DefaultCacheEntries bounds a Cache. Entries are decoded listing pages, so
// they stay small, but every workflow run adds a URL that is never asked for
// again once the run finishes.
const DefaultCacheEntries = 2048

// cacheKey separates entries by token, so one token's data and ETags are never
// used for another. The token is hashed to keep credentials out of the map.
type cacheKey struct {
	token [sha256.Size]byte
	url   string
}

func newCacheKey(token, url string) cacheKey {
	return cacheKey{token: sha256.Sum256([]byte(strings.TrimSpace(token))), url: url}
}

// CacheEntry is a decoded response and the ETag that revalidates it. Callers
// share Value and must not modify it.
type CacheEntry struct {
	ETag  string
	Value any
}

// Cache is a least-recently-used store for conditional requests. It is safe
// for concurrent use.
type Cache struct {
	mu    sync.Mutex
	max   int
	items map[cacheKey]*list.Element
	lru   *list.List // front = most recently used; values are *cacheItem
}

type cacheItem struct {
	key   cacheKey
	entry CacheEntry
}

// NewCache returns a cache holding at most maxEntries entries. A non-positive
// value means DefaultCacheEntries.
func NewCache(maxEntries int) *Cache {
	if maxEntries <= 0 {
		maxEntries = DefaultCacheEntries
	}
	return &Cache{max: maxEntries, items: make(map[cacheKey]*list.Element), lru: list.New()}
}

// Get returns the entry stored for url under token.
func (c *Cache) Get(token, url string) (CacheEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[newCacheKey(token, url)]
	if !ok {
		return CacheEntry{}, false
	}
	c.lru.MoveToFront(el)
	return el.Value.(*cacheItem).entry, true
}

// Put stores the entry for url under token. A response without an ETag cannot
// be revalidated, so it is not kept.
func (c *Cache) Put(token, url string, entry CacheEntry) {
	if entry.ETag == "" {
		return
	}
	key := newCacheKey(token, url)
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		el.Value.(*cacheItem).entry = entry
		c.lru.MoveToFront(el)
		return
	}
	c.items[key] = c.lru.PushFront(&cacheItem{key: key, entry: entry})
	for c.lru.Len() > c.max {
		oldest := c.lru.Back()
		c.lru.Remove(oldest)
		delete(c.items, oldest.Value.(*cacheItem).key)
	}
}

type passContextKey struct{}

// passMaxAge bounds how old a shared response can be. A client may sleep until
// GitHub's rate limit resets, and what it read before that is then out of date.
const passMaxAge = time.Minute

// pass holds the responses already read during one reconcile.
type pass struct {
	mu     sync.Mutex
	values map[cacheKey]passEntry
}

type passEntry struct {
	entry  CacheEntry
	readAt time.Time
}

// WithPass returns a context for one reconcile. Under it, a client may reuse a
// successful response that another has read for the same URL and token. The
// demand poller only provides responses and never reuses one, because a run that
// starts during a poll must have its jobs read again. Failures are not shared,
// so each client keeps its own retry behavior.
func WithPass(ctx context.Context) context.Context {
	return context.WithValue(ctx, passContextKey{}, &pass{values: make(map[cacheKey]passEntry)})
}

// PassValue returns the response read for url in this pass, or a zero entry.
// Only a fresh one can stand in for a request. Any other can still revalidate.
func PassValue(ctx context.Context, token, url string) (entry CacheEntry, fresh bool) {
	p, ok := ctx.Value(passContextKey{}).(*pass)
	if !ok {
		return CacheEntry{}, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	v, ok := p.values[newCacheKey(token, url)]
	return v.entry, ok && time.Since(v.readAt) <= passMaxAge
}

// SetPassValue records a successful response for the rest of the pass. It does
// nothing when ctx has no pass.
func SetPassValue(ctx context.Context, token, url string, entry CacheEntry) {
	p, ok := ctx.Value(passContextKey{}).(*pass)
	if !ok {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.values[newCacheKey(token, url)] = passEntry{entry: entry, readAt: time.Now()}
}
