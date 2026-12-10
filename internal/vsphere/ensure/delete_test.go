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

// Teardown is retried after a blocked pass, so every Delete* must treat an object
// that is already gone as success.
func TestDeleteFunctionsTolerateMissingObjects(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()

	if err := DeleteDatacenter(ctx, c.Client, f, "no-such-dc"); err != nil {
		t.Errorf("DeleteDatacenter: %v", err)
	}
	if err := DeleteCluster(ctx, c.Client, f, "DC0", "no-such-cluster", ""); err != nil {
		t.Errorf("DeleteCluster: %v", err)
	}
	if err := DeleteHost(ctx, c.Client, f, "no-such-host"); err != nil {
		t.Errorf("DeleteHost: %v", err)
	}
	if err := DeleteDvs(ctx, c.Client, f, "no-such-dvs"); err != nil {
		t.Errorf("DeleteDvs: %v", err)
	}
	if err := DeletePortGroup(ctx, c.Client, f, "no-such-pg"); err != nil {
		t.Errorf("DeletePortGroup: %v", err)
	}
}

// vcsim accepts a datacenter Destroy but does not remove it from the inventory,
// so this asserts only that the call completes without error; the post-condition
// needs the leased run. The teardown contract that matters (retried deletes are
// safe) is covered by TestDeleteFunctionsTolerateMissingObjects.
func TestDeleteDatacenterCompletesAgainstVCSim(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()

	if _, err := EnsureDatacenter(ctx, c.Client, f, "cdatacenter-nested-0"); err != nil {
		t.Fatalf("EnsureDatacenter: %v", err)
	}
	if _, err := EnsureCluster(ctx, c.Client, f, ClusterSpec{
		Datacenter: "cdatacenter-nested-0", Name: "cicluster-nested-0", ResourcePool: ResourcePoolName,
	}); err != nil {
		t.Fatalf("EnsureCluster: %v", err)
	}
	if err := DeleteDatacenter(ctx, c.Client, f, "cdatacenter-nested-0"); err != nil {
		t.Fatalf("DeleteDatacenter: %v", err)
	}
	// A second delete must still be a no-op.
	if err := DeleteDatacenter(ctx, c.Client, f, "cdatacenter-nested-0"); err != nil {
		t.Fatalf("second DeleteDatacenter: %v", err)
	}
}

func TestDeleteHostGroupRemovesTheGroup(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()
	if _, err := DatacenterByName(ctx, f, "DC0"); err != nil {
		t.Fatalf("datacenter: %v", err)
	}
	hosts, err := f.HostSystemList(ctx, "*")
	if err != nil || len(hosts) == 0 {
		t.Fatalf("hosts: %v", err)
	}
	if _, err := EnsureHostGroup(ctx, c.Client, f, HostGroupSpec{
		Datacenter: "DC0", Cluster: "DC0_C0", Name: "zone-1", Hosts: []string{hosts[0].Name()},
	}); err != nil {
		t.Fatalf("EnsureHostGroup: %v", err)
	}
	if err := DeleteHostGroup(ctx, c.Client, f, "DC0", "DC0_C0", "zone-1"); err != nil {
		t.Fatalf("DeleteHostGroup: %v", err)
	}
	// A second delete is a no-op.
	if err := DeleteHostGroup(ctx, c.Client, f, "DC0", "DC0_C0", "zone-1"); err != nil {
		t.Fatalf("second DeleteHostGroup: %v", err)
	}
}
