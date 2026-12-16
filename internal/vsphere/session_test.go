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
	"fmt"
	"net/url"
	"sync"
	"testing"

	"github.com/vmware/govmomi/simulator"
)

// startVCSim brings up an in-process vCenter with the stock model (DC0, one
// cluster, hosts, datastores) and returns its SDK URL.
func startVCSim(t *testing.T) string {
	t.Helper()
	return startVCSimWithDatacenters(t, 1)
}

// startVCSimWithDatacenters is startVCSim with a choice of how many datacenters
// the inventory holds, for the tests that need more than one to look at.
func startVCSimWithDatacenters(t *testing.T, datacenters int) string {
	t.Helper()
	m := simulator.VPX()
	m.Datacenter = datacenters
	m.Cluster = 1
	m.Host = 2
	m.Machine = 0
	if err := m.Create(); err != nil {
		t.Fatalf("vcsim model: %v", err)
	}
	srv := m.Service.NewServer()
	t.Cleanup(srv.Close)
	return srv.URL.String()
}

func cfgFor(t *testing.T, raw string) Config {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse vcsim url: %v", err)
	}
	return Config{
		URL:      raw,
		Username: u.User.Username(),
		Password: "any", // vcsim accepts any password when the user exists
		Insecure: true,
	}
}

func TestNewConnectsToVCenter(t *testing.T) {
	cfg := cfgFor(t, startVCSim(t))
	c, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer c.Logout(context.Background())

	if c.Finder() == nil {
		t.Fatal("Finder() is nil")
	}
	if _, err := c.Finder().Datacenter(context.Background(), "DC0"); err != nil {
		t.Fatalf("finder cannot see DC0: %v", err)
	}
	if c.Client == nil {
		t.Error("SOAP client is nil")
	}
	// The session must be authenticated as the configured user, not anonymously.
	session, err := c.SessionManager.UserSession(context.Background())
	if err != nil {
		t.Fatalf("UserSession: %v", err)
	}
	if session == nil || session.UserName != cfg.Username {
		t.Fatalf("session user = %+v, want %q", session, cfg.Username)
	}
	// vcsim serves no vAPI: the connection must still work, and say why REST is
	// missing rather than pretending it is there.
	if c.REST == nil && c.RESTErr == nil {
		t.Error("REST is nil but RESTErr does not explain it")
	}
}

// FinderAt hands out a finder per call instead of pinning the one the connection
// shares: two reconciles in different datacenters must not see each other's, and
// the shared finder must be left alone. The test runs under -race, which is the
// point of it: the old FinderAt wrote c.finder while every other reconcile read
// it.
func TestFinderAtIsolatesConcurrentDatacenters(t *testing.T) {
	cfg := cfgFor(t, startVCSimWithDatacenters(t, 2))
	ctx := context.Background()
	c, err := New(ctx, cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer c.Logout(ctx)

	// The shared finder is not pinned to anything, and must stay that way.
	shared := c.Finder()
	if _, err := shared.ClusterComputeResource(ctx, "DC0_C0"); err == nil {
		t.Fatal("the shared finder resolved a cluster without a datacenter: something pinned it")
	}

	const goroutines = 8
	const lookups = 5
	var wg sync.WaitGroup
	errs := make(chan error, goroutines)
	for i := 0; i < goroutines; i++ {
		dc := fmt.Sprintf("DC%d", i%2)
		wg.Add(1)
		go func(dc string) {
			defer wg.Done()
			for j := 0; j < lookups; j++ {
				f, err := c.FinderAt(ctx, dc)
				if err != nil {
					errs <- fmt.Errorf("FinderAt(%q): %w", dc, err)
					return
				}
				// Its own datacenter's cluster is visible ...
				if _, err := f.ClusterComputeResource(ctx, dc+"_C0"); err != nil {
					errs <- fmt.Errorf("FinderAt(%q) cannot see its own cluster: %w", dc, err)
					return
				}
				// ... and the other datacenter's is not: each finder is pinned to the
				// datacenter it asked for.
				other := "DC0"
				if dc == "DC0" {
					other = "DC1"
				}
				if _, err := f.ClusterComputeResource(ctx, other+"_C0"); err == nil {
					errs <- fmt.Errorf("FinderAt(%q) resolved %s_C0: the finders are not isolated", dc, other)
					return
				}
			}
		}(dc)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}

	if _, err := shared.ClusterComputeResource(ctx, "DC0_C0"); err == nil {
		t.Fatal("FinderAt pinned the shared finder to a datacenter")
	}
}

func TestNewRejectsBadConfig(t *testing.T) {
	if _, err := New(context.Background(), Config{}); err == nil {
		t.Fatal("New accepted an empty config")
	}
}

func TestNewRejectsUnreachableServer(t *testing.T) {
	// Port 1 on loopback: nothing listens, and the dial fails fast.
	_, err := New(context.Background(), Config{
		URL: "https://127.0.0.1:1/sdk", Username: "u", Password: "p", Insecure: true,
	})
	if err == nil {
		t.Fatal("New accepted an unreachable server")
	}
}

func TestFromEnvNamesTheMissingVariable(t *testing.T) {
	t.Setenv("GOVC_URL", "")
	t.Setenv("GOVC_USERNAME", "u")
	t.Setenv("GOVC_PASSWORD", "p")
	_, err := FromEnv()
	if err == nil {
		t.Fatal("FromEnv accepted a missing GOVC_URL")
	}
	if got := err.Error(); got == "" || !contains(got, "GOVC_URL") {
		t.Fatalf("error %q does not name GOVC_URL", got)
	}
}

func TestFromEnvReadsTheContract(t *testing.T) {
	t.Setenv("GOVC_URL", "https://vc.example.com/sdk")
	t.Setenv("GOVC_USERNAME", "user")
	t.Setenv("GOVC_PASSWORD", "pass")
	cfg, err := FromEnv()
	if err != nil {
		t.Fatalf("FromEnv: %v", err)
	}
	if cfg.URL != "https://vc.example.com/sdk" || cfg.Username != "user" || cfg.Password != "pass" {
		t.Fatalf("FromEnv returned %+v", cfg)
	}
}

func contains(haystack, needle string) bool {
	return len(haystack) >= len(needle) && (haystack == needle ||
		indexOf(haystack, needle) >= 0)
}

func indexOf(h, n string) int {
	for i := 0; i+len(n) <= len(h); i++ {
		if h[i:i+len(n)] == n {
			return i
		}
	}
	return -1
}
