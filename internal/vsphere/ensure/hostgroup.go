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
	"sort"
	"strings"

	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/soap"
	vimtypes "github.com/vmware/govmomi/vim25/types"
)

// HostGroupSpec is one DRS host group: the installer's zoneAffinity depends on
// it (host_groups.yml:12-40).
type HostGroupSpec struct {
	// Datacenter and Cluster locate the cluster the group belongs to.
	Datacenter string
	Cluster    string
	// Name is the group name: the failure domain's zone name.
	Name string
	// Hosts are the nested host addresses (their inventory names), which are the
	// hosts a failure domain's machines may run on.
	Hosts []string
}

// EnsureHostGroup converges a DRS host group, adding and removing hosts so the
// group matches the spec exactly. A group that silently keeps last run's hosts
// would place machines in the wrong zone.
func EnsureHostGroup(ctx context.Context, rt soap.RoundTripper, f *find.Finder, spec HostGroupSpec) (bool, error) {
	if strings.TrimSpace(spec.Name) == "" {
		return false, fmt.Errorf("ensure: host group name is required")
	}
	if strings.TrimSpace(spec.Cluster) == "" {
		return false, fmt.Errorf("ensure: cluster is required for host group %q", spec.Name)
	}
	if len(spec.Hosts) == 0 {
		return false, fmt.Errorf("ensure: host group %q needs at least one host", spec.Name)
	}

	if _, err := DatacenterByName(ctx, f, spec.Datacenter); err != nil {
		return false, fmt.Errorf("ensure: datacenter %q: %w", spec.Datacenter, err)
	}
	cluster, err := f.ClusterComputeResource(ctx, spec.Cluster)
	if err != nil {
		return false, fmt.Errorf("ensure: cluster %q: %w", spec.Cluster, err)
	}

	refs := make([]vimtypes.ManagedObjectReference, 0, len(spec.Hosts))
	for _, host := range spec.Hosts {
		hostSystem, err := f.HostSystem(ctx, host)
		if err != nil {
			return false, fmt.Errorf("ensure: host %q for group %q: %w", host, spec.Name, err)
		}
		refs = append(refs, hostSystem.Reference())
	}

	current, exists, err := hostGroupHosts(ctx, cluster, spec.Name)
	if err != nil {
		return false, err
	}
	if exists && sameHosts(current, refs) {
		return false, nil
	}

	operation := vimtypes.ArrayUpdateOperationAdd
	if exists {
		operation = vimtypes.ArrayUpdateOperationEdit
	}

	groupSpec := []vimtypes.ClusterGroupSpec{{
		ArrayUpdateSpec: vimtypes.ArrayUpdateSpec{Operation: operation},
		Info: &vimtypes.ClusterHostGroup{
			ClusterGroupInfo: vimtypes.ClusterGroupInfo{Name: spec.Name},
			Host:             refs,
		},
	}}

	configSpec := vimtypes.ClusterConfigSpecEx{GroupSpec: groupSpec}
	task, err := cluster.Reconfigure(ctx, &configSpec, true)
	if err != nil {
		return false, fmt.Errorf("ensure: configure host group %q: %w", spec.Name, err)
	}
	if err := task.Wait(ctx); err != nil {
		return false, fmt.Errorf("ensure: wait for host group %q: %w", spec.Name, err)
	}
	return true, nil
}

// hostGroupHosts reads a host group's current members.
func hostGroupHosts(ctx context.Context, cluster interface {
	Properties(context.Context, vimtypes.ManagedObjectReference, []string, any) error
	Reference() vimtypes.ManagedObjectReference
}, name string) ([]vimtypes.ManagedObjectReference, bool, error) {
	var props mo.ClusterComputeResource
	if err := cluster.Properties(ctx, cluster.Reference(), []string{"configurationEx"}, &props); err != nil {
		return nil, false, fmt.Errorf("ensure: read cluster configuration: %w", err)
	}
	if props.ConfigurationEx == nil {
		return nil, false, nil
	}
	info, ok := props.ConfigurationEx.(*vimtypes.ClusterConfigInfoEx)
	if !ok {
		return nil, false, nil
	}
	for _, group := range info.Group {
		hostGroup, ok := group.(*vimtypes.ClusterHostGroup)
		if !ok || hostGroup.Name != name {
			continue
		}
		return hostGroup.Host, true, nil
	}
	return nil, false, nil
}

// sameHosts compares two host sets, order independent.
func sameHosts(a, b []vimtypes.ManagedObjectReference) bool {
	if len(a) != len(b) {
		return false
	}
	left := make([]string, 0, len(a))
	right := make([]string, 0, len(b))
	for _, r := range a {
		left = append(left, r.Value)
	}
	for _, r := range b {
		right = append(right, r.Value)
	}
	sort.Strings(left)
	sort.Strings(right)
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}
