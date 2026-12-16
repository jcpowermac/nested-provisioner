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
	"strings"
	"testing"

	"github.com/vmware/govmomi"
	"github.com/vmware/govmomi/property"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/soap"
	vimtypes "github.com/vmware/govmomi/vim25/types"
)

// Teardown is retried after a blocked pass, so every Delete* must treat an object
// that is already gone as success.
func TestDeleteFunctionsTolerateMissingObjects(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()
	pinDatacenter(t, f, "DC0")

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

// vcsim accepts a datacenter Destroy but only removes an empty one: it answers
// ResourceInUse while the datacenter still holds a cluster, which a real vCenter
// does not do. So the teardown contract asserted here is the empty datacenter's;
// the post-condition needs the leased run. The contract that matters for retried
// deletes is covered by TestDeleteFunctionsTolerateMissingObjects.
func TestDeleteDatacenterCompletesAgainstVCSim(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()

	if _, err := EnsureDatacenter(ctx, c.Client, f, "cdatacenter-nested-0"); err != nil {
		t.Fatalf("EnsureDatacenter: %v", err)
	}
	if err := DeleteDatacenter(ctx, c.Client, f, "cdatacenter-nested-0"); err != nil {
		t.Fatalf("DeleteDatacenter: %v", err)
	}
	// A second delete must still be a no-op.
	if err := DeleteDatacenter(ctx, c.Client, f, "cdatacenter-nested-0"); err != nil {
		t.Fatalf("second DeleteDatacenter: %v", err)
	}
}

// A datacenter that still holds a cluster has not been deleted, whatever the
// fault's wording: reporting it is what makes the next pass retry instead of
// recording the object as gone.
func TestDeleteDatacenterReportsResourceInUse(t *testing.T) {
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
	err := DeleteDatacenter(ctx, c.Client, f, "cdatacenter-nested-0")
	if err == nil {
		t.Fatal("DeleteDatacenter reported success for a datacenter it did not remove")
	}
	if !strings.Contains(err.Error(), "ResourceInUse") {
		t.Fatalf("DeleteDatacenter error = %q, want the ResourceInUse fault", err)
	}
}

// taskLog lists the tasks vcsim recorded against obj, in the order they ran. The
// mode a host was in when it left the inventory is no longer readable, so this is
// how a test sees which vSphere operations teardown actually issued.
func taskLog(t *testing.T, c *govmomi.Client, obj vimtypes.ManagedObjectReference) []string {
	t.Helper()
	ctx := context.Background()
	pc := property.DefaultCollector(c.Client)
	var tm mo.TaskManager
	if err := pc.RetrieveOne(ctx, *c.ServiceContent.TaskManager, []string{"recentTask"}, &tm); err != nil {
		t.Fatalf("task manager: %v", err)
	}
	if len(tm.RecentTask) == 0 {
		return nil
	}
	var tasks []mo.Task
	if err := pc.Retrieve(ctx, tm.RecentTask, []string{"info"}, &tasks); err != nil {
		t.Fatalf("recent tasks: %v", err)
	}
	var names []string
	for _, task := range tasks {
		if task.Info.Entity != nil && *task.Info.Entity == obj {
			names = append(names, task.Info.Name)
		}
	}
	return names
}

// vSphere refuses to remove a host that is still in service, so the removal has to
// enter maintenance mode first and only then destroy the host.
func TestDeleteHostEntersMaintenanceModeBeforeRemoving(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()
	dc, err := f.Datacenter(ctx, "DC0")
	if err != nil {
		t.Fatalf("datacenter: %v", err)
	}
	f.SetDatacenter(dc)
	host, err := f.HostSystem(ctx, "DC0_C0_H0")
	if err != nil {
		t.Fatalf("host: %v", err)
	}

	if err := DeleteHost(ctx, c.Client, f, "DC0_C0_H0"); err != nil {
		t.Fatalf("DeleteHost: %v", err)
	}
	if _, err := f.HostSystem(ctx, "DC0_C0_H0"); !IsNotFound(err) {
		t.Fatalf("host is still in the inventory after its removal: %v", err)
	}
	got := taskLog(t, c, host.Reference())
	want := []string{"EnterMaintenanceMode", "Destroy"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("tasks for the host = %v, want %v: the host was not put into maintenance mode before it was removed", got, want)
	}
}

// A host already in maintenance is where the removal wants it: entering again is a
// move vSphere would have to refuse.
func TestDeleteHostDoesNotReenterMaintenanceMode(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()
	dc, err := f.Datacenter(ctx, "DC0")
	if err != nil {
		t.Fatalf("datacenter: %v", err)
	}
	f.SetDatacenter(dc)
	host, err := f.HostSystem(ctx, "DC0_C0_H1")
	if err != nil {
		t.Fatalf("host: %v", err)
	}
	task, err := host.EnterMaintenanceMode(ctx, 60, false, nil)
	if err != nil {
		t.Fatalf("EnterMaintenanceMode: %v", err)
	}
	if err := task.Wait(ctx); err != nil {
		t.Fatalf("wait for maintenance mode: %v", err)
	}

	if err := DeleteHost(ctx, c.Client, f, "DC0_C0_H1"); err != nil {
		t.Fatalf("DeleteHost: %v", err)
	}
	if _, err := f.HostSystem(ctx, "DC0_C0_H1"); !IsNotFound(err) {
		t.Fatalf("host is still in the inventory after its removal: %v", err)
	}
	// The one enter is this test's; teardown must not have added another.
	enters := 0
	for _, name := range taskLog(t, c, host.Reference()) {
		if name == "EnterMaintenanceMode" {
			enters++
		}
	}
	if enters != 1 {
		t.Fatalf("EnterMaintenanceMode ran %d times, want 1: a host already in maintenance was re-entered", enters)
	}
}

func TestDeleteHostGroupRemovesTheGroup(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()
	pinDatacenter(t, f, "DC0")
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

// "ResourceInUse" is the opposite of gone: the object is still there and
// something holds it. Swallowing it made a blocked teardown record the object as
// removed while vCenter still had it.
func TestIsAlreadyGoneDoesNotTreatResourceInUseAsGone(t *testing.T) {
	err := soap.WrapVimFault(&vimtypes.ResourceInUse{Type: "Datastore", Name: "ds-1"})
	if !strings.Contains(err.Error(), "ResourceInUse") {
		t.Fatalf("test fault reads %q, want it to name ResourceInUse", err)
	}
	if isAlreadyGone(err) {
		t.Fatalf("isAlreadyGone(%v) = true: an object still in use has not gone", err)
	}
}
