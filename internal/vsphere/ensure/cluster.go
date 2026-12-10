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

// ResourcePoolName is created inside every nested cluster, matching the Ansible
// (addhosts_vcenter.yml:205-212).
const ResourcePoolName = "ipi-ci-clusters"

// ClusterSpec is one nested cluster.
type ClusterSpec struct {
	// Datacenter is the nested datacenter to create it in.
	Datacenter string
	// Name is the cluster name.
	Name string
	// FullPath is set when the cluster already exists at this inventory path,
	// as the platform file gives it.
	FullPath string
	// ResourcePool is created inside the cluster when non-empty.
	ResourcePool string
}

// EnsureCluster converges a nested cluster, and its resource pool when asked.
//
// DRS and HA are configured the way the Ansible does (addhosts_vcenter.yml:43-70)
// because the installer's failure domains assume a DRS cluster.
func EnsureCluster(ctx context.Context, rt soap.RoundTripper, f *find.Finder, spec ClusterSpec) (bool, error) {
	if strings.TrimSpace(spec.Name) == "" {
		return false, fmt.Errorf("ensure: cluster name is required")
	}
	if strings.TrimSpace(spec.Datacenter) == "" {
		return false, fmt.Errorf("ensure: datacenter is required for cluster %q", spec.Name)
	}

	// Pin the finder to the datacenter first: every other lookup below is
	// relative to it, and the finder refuses cluster lookups without one.
	dc, err := DatacenterByName(ctx, f, spec.Datacenter)
	if err != nil {
		return false, fmt.Errorf("ensure: datacenter %q: %w", spec.Datacenter, err)
	}

	// A cluster given by full path is looked up as given, because the platform
	// file already points at the nested inventory.
	lookup := spec.Name
	if spec.FullPath != "" {
		lookup = spec.FullPath
	}
	if existing, err := f.ClusterComputeResource(ctx, lookup); err == nil {
		if spec.ResourcePool != "" {
			if _, err := EnsureResourcePool(ctx, f, existing, spec.ResourcePool); err != nil {
				return false, err
			}
		}
		return false, nil
	} else if !isNotFound(err) {
		return false, fmt.Errorf("ensure: look up cluster %q: %w", lookup, err)
	}
	hostFolder, err := dc.Folders(ctx)
	if err != nil {
		return false, fmt.Errorf("ensure: folders of %q: %w", spec.Datacenter, err)
	}

	cluster, err := hostFolder.HostFolder.CreateCluster(ctx, spec.Name, vimtypes.ClusterConfigSpecEx{
		DasConfig: &vimtypes.ClusterDasConfigInfo{
			Enabled: vimtypes.NewBool(true),
		},
		DrsConfig: &vimtypes.ClusterDrsConfigInfo{
			Enabled: vimtypes.NewBool(true),
		},
	})
	if err != nil {
		if isAlreadyExists(err) {
			return false, nil
		}
		return false, fmt.Errorf("ensure: create cluster %q: %w", spec.Name, err)
	}

	if spec.ResourcePool != "" {
		if _, err := EnsureResourcePool(ctx, f, cluster, spec.ResourcePool); err != nil {
			return false, err
		}
	}
	return true, nil
}

// EnsureResourcePool converges a resource pool inside a cluster.
func EnsureResourcePool(ctx context.Context, f *find.Finder, cluster *object.ClusterComputeResource, name string) (bool, error) {
	if strings.TrimSpace(name) == "" {
		return false, fmt.Errorf("ensure: resource pool name is required")
	}
	root, err := cluster.ResourcePool(ctx)
	if err != nil {
		return false, fmt.Errorf("ensure: root resource pool of cluster %q: %w", cluster.Name(), err)
	}

	// A pool named like its own root pool cannot exist twice: that is the pool.
	if root.Name() == name {
		return false, nil
	}

	// Child pools are read from the root pool's own property: v0.56 exposes no
	// Children() on ResourcePool.
	var props mo.ResourcePool
	if err := root.Properties(ctx, root.Reference(), []string{"resourcePool"}, &props); err == nil {
		for _, ref := range props.ResourcePool {
			pool := object.NewResourcePool(root.Client(), ref)
			if pool.Name() == name {
				return false, nil
			}
		}
	}

	// vSphere rejects a partially-populated allocation, and so does vcsim:
	// reservation, limit and shares are all required.
	allocation := func() *vimtypes.ResourceAllocationInfo {
		return &vimtypes.ResourceAllocationInfo{
			Reservation:           vimtypes.NewInt64(0),
			Limit:                 vimtypes.NewInt64(-1),
			ExpandableReservation: vimtypes.NewBool(false),
			Shares:                &vimtypes.SharesInfo{Level: vimtypes.SharesLevelNormal, Shares: 4000},
		}
	}
	if _, err := root.Create(ctx, name, vimtypes.ResourceConfigSpec{
		CpuAllocation:    *allocation(),
		MemoryAllocation: *allocation(),
	}); err != nil {
		if isAlreadyExists(err) {
			return false, nil
		}
		return false, fmt.Errorf("ensure: create resource pool %q in %q: %w", name, cluster.Name(), err)
	}
	return true, nil
}
