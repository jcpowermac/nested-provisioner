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
	"testing"
	"time"
)

// The cache exists because a client per reconcile leaks a keepalive goroutine
// and a vCenter session every pass (design §14.2, §14.10).
func TestCacheReusesAClient(t *testing.T) {
	cfg := cfgFor(t, startVCSim(t))
	fixed := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c := NewCache(CacheOptions{TTL: 10 * time.Minute, Now: func() time.Time { return fixed }})
	defer c.Close(context.Background())

	a, err := c.Get(context.Background(), cfg)
	if err != nil {
		t.Fatalf("first Get: %v", err)
	}
	b, err := c.Get(context.Background(), cfg)
	if err != nil {
		t.Fatalf("second Get: %v", err)
	}
	if a != b {
		t.Fatal("cache returned two different clients for the same config")
	}
	if got := c.Len(); got != 1 {
		t.Errorf("cache holds %d entries, want 1", got)
	}
}

func TestCacheExpires(t *testing.T) {
	cfg := cfgFor(t, startVCSim(t))
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c := NewCache(CacheOptions{TTL: time.Minute, Now: func() time.Time { return now }})
	defer c.Close(context.Background())

	a, err := c.Get(context.Background(), cfg)
	if err != nil {
		t.Fatalf("first Get: %v", err)
	}
	now = now.Add(2 * time.Minute)
	b, err := c.Get(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Get after expiry: %v", err)
	}
	if a == b {
		t.Fatal("cache returned the expired client")
	}
}

// A rotated credential must not keep serving the old client: the caller
// invalidates and the next Get reconnects.
func TestCacheInvalidate(t *testing.T) {
	cfg := cfgFor(t, startVCSim(t))
	c := NewCache(CacheOptions{TTL: time.Hour})
	defer c.Close(context.Background())

	a, err := c.Get(context.Background(), cfg)
	if err != nil {
		t.Fatalf("first Get: %v", err)
	}
	c.Invalidate(cfg)
	b, err := c.Get(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Get after invalidate: %v", err)
	}
	if a == b {
		t.Fatal("cache served the invalidated client")
	}
}

func TestCacheDoesNotCrossVCenters(t *testing.T) {
	cfg1 := cfgFor(t, startVCSim(t))
	cfg2 := cfgFor(t, startVCSim(t))
	c := NewCache(CacheOptions{TTL: time.Hour})
	defer c.Close(context.Background())

	a, err := c.Get(context.Background(), cfg1)
	if err != nil {
		t.Fatalf("Get cfg1: %v", err)
	}
	b, err := c.Get(context.Background(), cfg2)
	if err != nil {
		t.Fatalf("Get cfg2: %v", err)
	}
	if a == b {
		t.Fatal("two vCenters share one client")
	}
	if got := c.Len(); got != 2 {
		t.Errorf("cache holds %d entries, want 2", got)
	}
}

func TestCacheCloseIsIdempotent(t *testing.T) {
	cfg := cfgFor(t, startVCSim(t))
	c := NewCache(CacheOptions{TTL: time.Hour})
	if _, err := c.Get(context.Background(), cfg); err != nil {
		t.Fatalf("Get: %v", err)
	}
	c.Close(context.Background())
	c.Close(context.Background())
}

// Expiry must not break a client another reconcile is still using: it is the
// caller's job to finish, and Close is the only place that logs out.
func TestCacheExpiryLeavesTheOldClientUsable(t *testing.T) {
	cfg := cfgFor(t, startVCSim(t))
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c := NewCache(CacheOptions{TTL: time.Minute, Now: func() time.Time { return now }})
	defer c.Close(context.Background())

	old, err := c.Get(context.Background(), cfg)
	if err != nil {
		t.Fatalf("first Get: %v", err)
	}
	now = now.Add(2 * time.Minute)
	if _, err := c.Get(context.Background(), cfg); err != nil {
		t.Fatalf("Get after expiry: %v", err)
	}

	// The session that was evicted must still answer, because an in-flight clone
	// on it is not the cache's to cancel.
	if _, err := old.Finder().Datacenter(context.Background(), "DC0"); err != nil {
		t.Fatalf("evicted client was logged out under an in-flight caller: %v", err)
	}
}

// An expired client is not leaked: it moves to the retired list, where the grace
// window keeps an in-flight caller safe and the sweep later logs it out.
func TestCacheRetiresAnExpiredClient(t *testing.T) {
	cfg := cfgFor(t, startVCSim(t))
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c := NewCache(CacheOptions{TTL: time.Minute, Now: func() time.Time { return now }})
	defer c.Close(context.Background())

	old, err := c.Get(context.Background(), cfg)
	if err != nil {
		t.Fatalf("first Get: %v", err)
	}
	now = now.Add(2 * time.Minute)
	if _, err := c.Get(context.Background(), cfg); err != nil {
		t.Fatalf("Get after expiry: %v", err)
	}
	if got := c.RetiredLen(); got != 1 {
		t.Fatalf("cache retired %d clients, want 1: an expired client that is neither cached nor retired leaks its session", got)
	}
	if _, err := old.Finder().Datacenter(context.Background(), "DC0"); err != nil {
		t.Fatalf("retired client was logged out inside its grace window: %v", err)
	}
}

// A retired client is logged out once its grace window closes: the session, the
// vAPI session and the keepalive goroutine must not outlive the entry the cache
// dropped.
func TestCacheLogsOutARetiredClientAfterTheGraceWindow(t *testing.T) {
	cfg := cfgFor(t, startVCSim(t))
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c := NewCache(CacheOptions{TTL: time.Minute, Now: func() time.Time { return now }})
	defer c.Close(context.Background())

	old, err := c.Get(context.Background(), cfg)
	if err != nil {
		t.Fatalf("first Get: %v", err)
	}
	now = now.Add(2 * time.Minute)
	if _, err := c.Get(context.Background(), cfg); err != nil {
		t.Fatalf("Get after expiry: %v", err)
	}

	// Past the grace window, which is a TTL of its own from the retirement.
	now = now.Add(2 * time.Minute)
	if _, err := c.Get(context.Background(), cfg); err != nil {
		t.Fatalf("Get after the grace window: %v", err)
	}
	// The retired entry is gone. The one that replaced it has expired by now too,
	// so it holds the retired slot in its place (and is logged out a window later).
	if got := c.RetiredLen(); got != 1 {
		t.Fatalf("cache holds %d retired clients after the grace window, want the replacement only", got)
	}
	if _, err := old.Finder().Datacenter(context.Background(), "DC0"); err == nil {
		t.Fatal("retired client still authenticated after its grace window: its session was never logged out")
	}
}

// Close is the last chance to end a retired session: an expired client that is
// still inside its grace window is logged out too.
func TestCacheCloseLogsOutRetiredClients(t *testing.T) {
	cfg := cfgFor(t, startVCSim(t))
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c := NewCache(CacheOptions{TTL: time.Minute, Now: func() time.Time { return now }})

	old, err := c.Get(context.Background(), cfg)
	if err != nil {
		t.Fatalf("first Get: %v", err)
	}
	now = now.Add(2 * time.Minute)
	if _, err := c.Get(context.Background(), cfg); err != nil {
		t.Fatalf("Get after expiry: %v", err)
	}

	c.Close(context.Background())
	if _, err := old.Finder().Datacenter(context.Background(), "DC0"); err == nil {
		t.Fatal("Close left a retired client logged in")
	}
}

// Concurrent callers that coalesce on one singleflight receive the same *Client
// pointer; the second caller must not log out the shared session.
func TestCacheConcurrentGetDoesNotLogoutSharedClient(t *testing.T) {
	cfg := cfgFor(t, startVCSim(t))
	c := NewCache(CacheOptions{TTL: time.Minute})
	defer c.Close(context.Background())

	const callers = 8
	clients := make([]*Client, callers)
	errs := make([]error, callers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range callers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			clients[idx], errs[idx] = c.Get(context.Background(), cfg)
		}(i)
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d Get: %v", i, err)
		}
		if clients[i] != clients[0] {
			t.Fatalf("caller %d got a different client instance", i)
		}
	}
	if _, err := clients[0].Finder().Datacenter(context.Background(), "DC0"); err != nil {
		t.Fatalf("shared client was logged out after concurrent Get: %v", err)
	}
}
