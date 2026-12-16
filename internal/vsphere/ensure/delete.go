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
	"fmt"
	"strings"

	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/soap"
	vimtypes "github.com/vmware/govmomi/vim25/types"
)

// The Delete* functions are the teardown half of each Ensure*. They are all the
// same shape: resolve by name, destroy, and treat "already gone" as success,
// because teardown is retried after a blocked pass.

// DeleteDatacenter removes a nested datacenter and everything in it.
func DeleteDatacenter(ctx context.Context, rt soap.RoundTripper, f *find.Finder, name string) error {
	dc, err := f.Datacenter(ctx, name)
	if err != nil {
		if IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("ensure: look up datacenter %q: %w", name, err)
	}
	task, err := dc.Destroy(ctx)
	if err != nil {
		if IsNotFound(err) || isAlreadyGone(err) {
			return nil
		}
		return fmt.Errorf("ensure: destroy datacenter %q: %w", name, err)
	}
	return waitOrGone(ctx, task, "datacenter "+name)
}

// DeleteCluster removes a nested cluster, by name or by the full path the spec
// gave.
func DeleteCluster(ctx context.Context, rt soap.RoundTripper, f *find.Finder, datacenter, name, fullPath string) error {
	f, _, err := finderAt(ctx, rt, datacenter)
	if err != nil {
		if IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("ensure: datacenter %q: %w", datacenter, err)
	}
	lookup := name
	if strings.TrimSpace(fullPath) != "" {
		lookup = fullPath
	}
	cluster, err := f.ClusterComputeResource(ctx, lookup)
	if err != nil {
		if IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("ensure: look up cluster %q: %w", lookup, err)
	}
	task, err := cluster.Destroy(ctx)
	if err != nil {
		if isAlreadyGone(err) {
			return nil
		}
		return fmt.Errorf("ensure: destroy cluster %q: %w", name, err)
	}
	return waitOrGone(ctx, task, "cluster "+name)
}

// maintenanceTimeoutSeconds bounds how long a host may take to reach maintenance
// mode before teardown reports it. A host still running the installer's VMs
// cannot be evacuated in a reconcile, and teardown converges over retries instead
// of holding a worker for longer.
const maintenanceTimeoutSeconds = 300

// DeleteHost removes a nested ESXi host from its cluster.
//
// vSphere refuses to remove a host that is in service ("The operation is not
// allowed in the current state"), so the host is put into maintenance mode first,
// waited for, and only then removed from its cluster.
func DeleteHost(ctx context.Context, rt soap.RoundTripper, f *find.Finder, address string) error {
	host, err := f.HostSystem(ctx, address)
	if err != nil {
		if IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("ensure: look up host %q: %w", address, err)
	}
	if err := enterMaintenanceForRemoval(ctx, host); err != nil {
		return err
	}
	task, err := host.Destroy(ctx)
	if err != nil {
		if isAlreadyGone(err) {
			return nil
		}
		return fmt.Errorf("ensure: destroy host %q: %w", address, err)
	}
	return waitOrGone(ctx, task, "host "+address)
}

// enterMaintenanceForRemoval puts a host into maintenance mode unless it is
// already there, and waits for the move. A host that is already in maintenance, or
// no longer connected (vSphere allows a disconnected host to be removed), is where
// the removal wants it: no second enter, no error.
func enterMaintenanceForRemoval(ctx context.Context, host *object.HostSystem) error {
	var props mo.HostSystem
	if err := host.Properties(ctx, host.Reference(), []string{"runtime.inMaintenanceMode", "runtime.connectionState"}, &props); err != nil {
		if IsNotFound(err) || isAlreadyGone(err) {
			return nil
		}
		return fmt.Errorf("ensure: state of host %q: %w", host.Name(), err)
	}
	if props.Runtime.InMaintenanceMode || props.Runtime.ConnectionState != vimtypes.HostSystemConnectionStateConnected {
		return nil
	}
	task, err := host.EnterMaintenanceMode(ctx, maintenanceTimeoutSeconds, false, nil)
	if err != nil {
		if IsNotFound(err) || isAlreadyGone(err) {
			return nil
		}
		return fmt.Errorf("ensure: put host %q into maintenance mode: %w", host.Name(), err)
	}
	if err := task.Wait(ctx); err != nil {
		if IsNotFound(err) || isAlreadyGone(err) {
			return nil
		}
		return fmt.Errorf("ensure: wait for host %q to enter maintenance mode: %w", host.Name(), err)
	}
	return nil
}

// DeleteDvs removes a distributed switch and its portgroups.
func DeleteDvs(ctx context.Context, rt soap.RoundTripper, f *find.Finder, name string) error {
	network, err := f.Network(ctx, name)
	if err != nil {
		if IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("ensure: look up dvswitch %q: %w", name, err)
	}
	dvs, ok := network.(*object.DistributedVirtualSwitch)
	if !ok {
		return fmt.Errorf("ensure: %q is not a dvswitch", name)
	}
	task, err := dvs.Destroy(ctx)
	if err != nil {
		if isAlreadyGone(err) {
			return nil
		}
		return fmt.Errorf("ensure: destroy dvswitch %q: %w", name, err)
	}
	return waitOrGone(ctx, task, "dvswitch "+name)
}

// DeletePortGroup removes one portgroup, leaving its switch alone.
func DeletePortGroup(ctx context.Context, rt soap.RoundTripper, f *find.Finder, name string) error {
	network, err := f.Network(ctx, name)
	if err != nil {
		if IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("ensure: look up portgroup %q: %w", name, err)
	}
	pg, ok := network.(*object.DistributedVirtualPortgroup)
	if !ok {
		return fmt.Errorf("ensure: %q is not a distributed portgroup", name)
	}
	task, err := pg.Destroy(ctx)
	if err != nil {
		if isAlreadyGone(err) {
			return nil
		}
		return fmt.Errorf("ensure: destroy portgroup %q: %w", name, err)
	}
	return waitOrGone(ctx, task, "portgroup "+name)
}

// DeleteDvsHostMember removes a host from a distributed switch. A host that is
// not a member is already where teardown wants it.
func DeleteDvsHostMember(ctx context.Context, dvs *object.DistributedVirtualSwitch, host *object.HostSystem) error {
	members, configVersion, err := dvsHostMembers(ctx, dvs)
	if err != nil {
		return err
	}
	member := false
	for _, m := range members {
		if m.Config.Host != nil && *m.Config.Host == host.Reference() {
			member = true
			break
		}
	}
	if !member {
		return nil
	}
	task, err := dvs.Reconfigure(ctx, dvsHostReconfigureSpec(configVersion,
		vimtypes.DistributedVirtualSwitchHostMemberConfigSpec{
			Operation: string(vimtypes.ConfigSpecOperationRemove),
			Host:      host.Reference(),
		}))
	if err != nil {
		if isAlreadyGone(err) {
			return nil
		}
		return fmt.Errorf("ensure: remove host %q from dvswitch %q: %w", host.Name(), dvs.Name(), err)
	}
	return waitOrGone(ctx, task, "host "+host.Name()+" leaving dvswitch "+dvs.Name())
}

// DeleteHostGroup removes a DRS host group.
func DeleteHostGroup(ctx context.Context, rt soap.RoundTripper, f *find.Finder, datacenter, clusterName, name string) error {
	f, _, err := finderAt(ctx, rt, datacenter)
	if err != nil {
		if IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("ensure: datacenter %q: %w", datacenter, err)
	}
	cluster, err := f.ClusterComputeResource(ctx, clusterName)
	if err != nil {
		if IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("ensure: cluster %q: %w", clusterName, err)
	}

	_, exists, err := hostGroupHosts(ctx, cluster, name)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}

	spec := vimtypes.ClusterConfigSpecEx{
		GroupSpec: []vimtypes.ClusterGroupSpec{{
			// Remove identifies the entry by RemoveKey, not by Info: that is the
			// ArrayUpdateSpec contract, and passing Info instead makes vSphere
			// (and vcsim) fail to find the entry.
			ArrayUpdateSpec: vimtypes.ArrayUpdateSpec{
				Operation: vimtypes.ArrayUpdateOperationRemove,
				RemoveKey: name,
			},
		}},
	}
	task, err := cluster.Reconfigure(ctx, &spec, true)
	if err != nil {
		return fmt.Errorf("ensure: remove host group %q: %w", name, err)
	}
	return waitOrGone(ctx, task, "host group "+name)
}

// waitOrGone waits for a destroy task, treating "the object is already gone" as
// success. Teardown retries, and a retry after a lost response must not fail.
func waitOrGone(ctx context.Context, task *object.Task, what string) error {
	if err := task.Wait(ctx); err != nil {
		if IsNotFound(err) || isAlreadyGone(err) {
			return nil
		}
		return fmt.Errorf("ensure: wait for %s: %w", what, err)
	}
	return nil
}

// isAlreadyGone reports the faults vSphere returns when the object a task was
// operating on has disappeared: benign on a retried teardown.
//
// "ResourceInUse" is deliberately not one of them: it means the object is still
// there and something holds it, so the teardown has not succeeded and the pass
// has to report it rather than forget the object.
func isAlreadyGone(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "ManagedObjectNotFound") ||
		strings.Contains(msg, "was not found") ||
		strings.Contains(msg, "has already been deleted")
}
