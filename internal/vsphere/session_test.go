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
	"net/url"
	"testing"

	"github.com/vmware/govmomi/simulator"
)

// startVCSim brings up an in-process vCenter with the stock model (DC0, one
// cluster, hosts, datastores) and returns its SDK URL.
func startVCSim(t *testing.T) string {
	t.Helper()
	m := simulator.VPX()
	m.Datacenter = 1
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
