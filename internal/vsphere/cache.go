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

// connectTimeout bounds one dial, so a vCenter that accepts the TCP connection
// and then says nothing cannot wedge every caller waiting on the same key.
const connectTimeout = 60 * time.Second

// logoutTimeout bounds a logout the cache does on its own account (a duplicate
// connection it is discarding, an expired one it is retiring). It must not use a
// caller's context: the caller has usually moved on.
const logoutTimeout = 10 * time.Second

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

// retiredEntry is a client whose TTL has passed and which may still be in use by
// an in-flight reconcile. It is logged out once its grace window closes, which is
// what stops an expiry from leaking a vCenter session, a vAPI session and a
// keepalive goroutine.
type retiredEntry struct {
	client      *Client
	logoutAfter time.Time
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
	// retireGrace is how long an expired client stays alive after its TTL. A
	// reconcile can hold a client for the length of a clone, so an expiry must not
	// log out a session someone is still using; it must also not be forever.
	retireGrace time.Duration

	mu      sync.Mutex
	entries map[string]*cacheEntry
	retired []retiredEntry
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
	// A whole TTL of grace: the expired client is kept exactly as long again as it
	// was fresh, which is longer than any single reconcile.
	c.retireGrace = c.ttl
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
	expired := c.sweepLocked()
	var hit *Client
	if e, ok := c.entries[key]; ok {
		if c.now().Before(e.expires) {
			hit = e.client
		} else {
			// Expired. Deliberately not logged out here: another environment may be
			// mid-clone on this client, and logging out would abort it. It moves to
			// the retired list instead, where it is logged out once the grace window
			// closes — expiry must not leak the session either.
			delete(c.entries, key)
			c.retired = append(c.retired, retiredEntry{
				client:      e.client,
				logoutAfter: c.now().Add(c.retireGrace),
			})
		}
	}
	c.mu.Unlock()
	logoutAll(expired)
	if hit != nil {
		return hit, nil
	}

	// Collapse the connect: one goroutine dials, the rest wait for its result.
	v, err, _ := c.inflight.Do(key, func() (any, error) {
		// The dial outlives the first caller's context. A caller that gives up
		// (its reconcile was cancelled) must not fail the others waiting on the
		// same key, and must not leave them without a client.
		dialCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), connectTimeout)
		defer cancel()
		return New(dialCtx, cfg)
	})
	if err != nil {
		return nil, err
	}
	client, ok := v.(*Client)
	if !ok {
		return nil, context.Canceled
	}

	c.mu.Lock()
	// Another goroutine may have connected while we were dialling; keep one and
	// drop this one, on our own clock rather than a caller's. Singleflight
	// waiters all receive the same client pointer, so never log out e.client.
	if e, ok := c.entries[key]; ok {
		if c.now().Before(e.expires) {
			c.mu.Unlock()
			if e.client != client {
				logout(client)
			}
			return e.client, nil
		}
		if e.client != client {
			c.retired = append(c.retired, retiredEntry{
				client:      e.client,
				logoutAfter: c.now().Add(c.retireGrace),
			})
		}
	}
	c.entries[key] = &cacheEntry{client: client, expires: c.now().Add(c.ttl)}
	c.mu.Unlock()
	return client, nil
}

// sweepLocked removes the retired clients whose grace window has closed and
// returns them, so the caller can log them out outside the lock.
func (c *Cache) sweepLocked() []*Client {
	now := c.now()
	var dead []*Client
	kept := c.retired[:0]
	for _, r := range c.retired {
		if now.Before(r.logoutAfter) {
			kept = append(kept, r)
			continue
		}
		dead = append(dead, r.client)
	}
	c.retired = kept
	return dead
}

// logout ends a session without holding the cache's lock and without a caller's
// context, which may already be cancelled.
func logout(client *Client) {
	ctx, cancel := context.WithTimeout(context.Background(), logoutTimeout)
	defer cancel()
	client.Logout(ctx)
}

func logoutAll(clients []*Client) {
	for _, client := range clients {
		logout(client)
	}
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
		logout(e.client)
	}
}

// Len is the number of cached clients, for tests and metrics.
func (c *Cache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// RetiredLen is the number of expired clients still inside their grace window,
// for tests and metrics.
func (c *Cache) RetiredLen() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.retired)
}

// Close logs out every cached client, and every retired one: shutdown is the one
// moment nothing can still be using them. Safe to call more than once.
func (c *Cache) Close(ctx context.Context) {
	c.mu.Lock()
	entries := c.entries
	c.entries = map[string]*cacheEntry{}
	retired := c.retired
	c.retired = nil
	c.mu.Unlock()
	logoutCtx := ctx
	if logoutCtx == nil || logoutCtx.Err() != nil {
		var cancel context.CancelFunc
		logoutCtx, cancel = context.WithTimeout(context.Background(), logoutTimeout)
		defer cancel()
	}
	for _, e := range entries {
		e.client.Logout(logoutCtx)
	}
	for _, r := range retired {
		r.client.Logout(logoutCtx)
	}
}
