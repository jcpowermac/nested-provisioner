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

package ensure

import (
	"context"
	"testing"
)

// vcsim fabricates a host for AddStandaloneHost, so the create path and the
// precondition checks are exercised here; whether a real ESXi answers is the
// leased run's job.
func TestEnsureHostRequiresAddressDatacenterAndCredentials(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()

	cases := map[string]HostSpec{
		"address":    {Datacenter: "DC0", Username: "root", Password: "pw"},
		"datacenter": {Address: "10.0.0.5", Username: "root", Password: "pw"},
		"username":   {Address: "10.0.0.5", Datacenter: "DC0", Password: "pw"},
		"password":   {Address: "10.0.0.5", Datacenter: "DC0", Username: "root"},
	}
	for name, spec := range cases {
		if _, err := EnsureHost(ctx, c.Client, f, spec); err == nil {
			t.Errorf("EnsureHost accepted a spec without %s", name)
		}
	}
}

func TestEnsureHostRejectsAnUnknownDatacenter(t *testing.T) {
	c, f := startVCSim(t)
	_, err := EnsureHost(context.Background(), c.Client, f, HostSpec{
		Address: "10.0.0.5", Datacenter: "nope", Username: "root", Password: "pw",
	})
	if err == nil {
		t.Fatal("EnsureHost accepted an unknown datacenter")
	}
}

func TestEnsureHostRejectsAnUnknownCluster(t *testing.T) {
	c, f := startVCSim(t)
	_, err := EnsureHost(context.Background(), c.Client, f, HostSpec{
		Address: "10.0.0.5", Datacenter: "DC0", Cluster: "nope", Username: "root", Password: "pw",
	})
	if err == nil {
		t.Fatal("EnsureHost accepted an unknown cluster")
	}
}

// An address that is already a host is not an error and not a create, whichever
// cluster it lives in: re-running a reconcile must be a no-op.
func TestEnsureHostIsIdempotentForAnExistingHost(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()
	if _, err := DatacenterByName(ctx, f, "DC0"); err != nil {
		t.Fatalf("datacenter: %v", err)
	}
	// The stock model already has hosts; take one by its inventory name.
	hosts, err := f.HostSystemList(ctx, "*")
	if err != nil || len(hosts) == 0 {
		t.Fatalf("hosts: %v (%d)", err, len(hosts))
	}
	address := hosts[0].Name()

	created, err := EnsureHost(ctx, c.Client, f, HostSpec{
		Address: address, Datacenter: "DC0", Username: "root", Password: "pw",
	})
	if err != nil {
		t.Fatalf("EnsureHost for an existing host: %v", err)
	}
	if created {
		t.Fatal("EnsureHost reported created=true for a host that already exists")
	}
}
