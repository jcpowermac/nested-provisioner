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

// vcsim implements ReconfigureComputeResource's updateGroups, so the create and
// idempotency paths are exercised here.
func TestEnsureHostGroupCreates(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()
	if _, err := DatacenterByName(ctx, f, "DC0"); err != nil {
		t.Fatalf("datacenter: %v", err)
	}
	hosts, err := f.HostSystemList(ctx, "*")
	if err != nil || len(hosts) < 2 {
		t.Fatalf("hosts: %v (%d)", err, len(hosts))
	}

	created, err := EnsureHostGroup(ctx, c.Client, f, HostGroupSpec{
		Datacenter: "DC0",
		Cluster:    "DC0_C0",
		Name:       "zone-1",
		Hosts:      []string{hosts[0].Name(), hosts[1].Name()},
	})
	if err != nil {
		t.Fatalf("EnsureHostGroup: %v", err)
	}
	if !created {
		t.Fatal("EnsureHostGroup reported created=false for a missing group")
	}
}

func TestEnsureHostGroupIsIdempotent(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()
	if _, err := DatacenterByName(ctx, f, "DC0"); err != nil {
		t.Fatalf("datacenter: %v", err)
	}
	hosts, err := f.HostSystemList(ctx, "*")
	if err != nil || len(hosts) < 1 {
		t.Fatalf("hosts: %v (%d)", err, len(hosts))
	}
	spec := HostGroupSpec{
		Datacenter: "DC0", Cluster: "DC0_C0", Name: "zone-1",
		Hosts: []string{hosts[0].Name()},
	}

	if _, err := EnsureHostGroup(ctx, c.Client, f, spec); err != nil {
		t.Fatalf("first call: %v", err)
	}
	created, err := EnsureHostGroup(ctx, c.Client, f, spec)
	if err != nil {
		t.Fatalf("second call: %v", err)
	}
	if created {
		t.Fatal("EnsureHostGroup is not idempotent")
	}
}

func TestEnsureHostGroupValidatesInput(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()

	cases := map[string]HostGroupSpec{
		"name":    {Datacenter: "DC0", Cluster: "DC0_C0", Hosts: []string{"h"}},
		"cluster": {Datacenter: "DC0", Name: "g", Hosts: []string{"h"}},
		"hosts":   {Datacenter: "DC0", Cluster: "DC0_C0", Name: "g"},
	}
	for name, spec := range cases {
		if _, err := EnsureHostGroup(ctx, c.Client, f, spec); err == nil {
			t.Errorf("EnsureHostGroup accepted a spec with no %s", name)
		}
	}

	// A group naming a host that does not exist must fail rather than create an
	// empty group the installer's zoneAffinity would silently ignore.
	if _, err := EnsureHostGroup(ctx, c.Client, f, HostGroupSpec{
		Datacenter: "DC0", Cluster: "DC0_C0", Name: "g", Hosts: []string{"no-such-host"},
	}); err == nil {
		t.Error("EnsureHostGroup accepted an unknown host")
	}
}
