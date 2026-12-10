/*
Copyright 2026 The nested-provisioner Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package vsphere

import (
	"context"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

// DefaultCacheTTL bounds how long a connection is reused before it is replaced.
// vCenter sessions idle out server-side; a fresh client every TTL is cheaper
// than discovering a dead one mid-deploy.
const DefaultCacheTTL = 30 * time.Minute

// CacheOptions configures a Cache.
type CacheOptions struct {
	// TTL is how long a client is reused. Zero means DefaultCacheTTL.
	TTL time.Duration
	// Now is injectable for tests.
	Now func() time.Time
}

type cacheEntry struct {
	client  *Client
	expires time.Time
}

// Cache holds one client per vCenter, because a client per reconcile leaks a
// keepalive goroutine and a vCenter session every pass: fifteen concurrent
// environments would exhaust SessionManager (design §14.2, §14.10).
//
// The key is URL+username. A rotated password therefore keeps the old key, which
// is deliberate: the caller Invalidates on an auth failure, and that is the only
// moment the cache knows the credential changed.
type Cache struct {
	ttl time.Duration
	now func() time.Time

	mu      sync.Mutex
	entries map[string]*cacheEntry
	// inflight collapses concurrent connects for the same vCenter: fifteen
	// reconciles arriving together must not open fifteen sessions and log
	// fourteen of them out (design §14.2).
	inflight singleflight.Group
}

// NewCache returns a cache. Close it on shutdown so sessions are logged out.
func NewCache(opts CacheOptions) *Cache {
	c := &Cache{ttl: opts.TTL, now: opts.Now, entries: map[string]*cacheEntry{}}
	if c.ttl <= 0 {
		c.ttl = DefaultCacheTTL
	}
	if c.now == nil {
		c.now = time.Now
	}
	return c
}

func cacheKey(cfg Config) string { return cfg.URL + "\x00" + cfg.Username }

// Get returns a cached client or connects a new one.
func (c *Cache) Get(ctx context.Context, cfg Config) (*Client, error) {
	key := cacheKey(cfg)

	c.mu.Lock()
	if e, ok := c.entries[key]; ok {
		if c.now().Before(e.expires) {
			c.mu.Unlock()
			return e.client, nil
		}
		// Expired. Deliberately not logged out here: another environment may be
		// mid-clone on this client. Close() is the only place that logs out, so
		// an expiry can never abort someone else's in-flight work.
		delete(c.entries, key)
		c.mu.Unlock()
	} else {
		c.mu.Unlock()
	}

	// Collapse the connect: one goroutine dials, the rest wait for its result.
	v, err, _ := c.inflight.Do(key, func() (any, error) {
		return New(ctx, cfg)
	})
	if err != nil {
		return nil, err
	}
	client, ok := v.(*Client)
	if !ok {
		return nil, context.Canceled
	}

	c.mu.Lock()
	// Another goroutine may have connected while we were dialling; keep one.
	if e, ok := c.entries[key]; ok && c.now().Before(e.expires) {
		c.mu.Unlock()
		client.Logout(ctx)
		return e.client, nil
	}
	c.entries[key] = &cacheEntry{client: client, expires: c.now().Add(c.ttl)}
	c.mu.Unlock()
	return client, nil
}

// Invalidate drops the client for cfg and logs it out. Call it on an auth
// failure so the next Get reconnects with the current Secret.
func (c *Cache) Invalidate(cfg Config) {
	key := cacheKey(cfg)
	c.mu.Lock()
	e, ok := c.entries[key]
	delete(c.entries, key)
	c.mu.Unlock()
	if ok {
		e.client.Logout(context.Background())
	}
}

// Len is the number of cached clients, for tests and metrics.
func (c *Cache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// Close logs out every cached client. Safe to call more than once.
func (c *Cache) Close(ctx context.Context) {
	c.mu.Lock()
	entries := c.entries
	c.entries = map[string]*cacheEntry{}
	c.mu.Unlock()
	for _, e := range entries {
		e.client.Logout(ctx)
	}
}
