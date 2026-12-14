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
	"github.com/vmware/govmomi/property"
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
		// Converge, do not just find: a cluster created before this ran, or created
		// by a failed pass, still has to end up with DRS and HA configured.
		if err := configureCluster(ctx, existing); err != nil {
			return false, err
		}
		if spec.ResourcePool != "" {
			if _, err := EnsureResourcePool(ctx, f, existing, spec.ResourcePool); err != nil {
				return false, err
			}
		}
		return false, nil
	} else if !IsNotFound(err) {
		return false, fmt.Errorf("ensure: look up cluster %q: %w", lookup, err)
	}
	hostFolder, err := dc.Folders(ctx)
	if err != nil {
		return false, fmt.Errorf("ensure: folders of %q: %w", spec.Datacenter, err)
	}

	// Created plain, then configured: vCenter rejects enabling HA in the create
	// spec ("A specified parameter was not correct: spec.dasConfig"). The Ansible
	// splits it the same way (addhosts_vcenter.yml:43-70).
	cluster, err := hostFolder.HostFolder.CreateCluster(ctx, spec.Name, vimtypes.ClusterConfigSpecEx{})
	if err != nil {
		if isAlreadyExists(err) {
			return false, nil
		}
		return false, fmt.Errorf("ensure: create cluster %q: %w", spec.Name, err)
	}

	if err := configureCluster(ctx, cluster); err != nil {
		return false, err
	}
	if spec.ResourcePool != "" {
		if _, err := EnsureResourcePool(ctx, f, cluster, spec.ResourcePool); err != nil {
			return false, err
		}
	}
	return true, nil
}

// resourcePoolNamed reports whether the cluster's root pool, or one of its
// children, already has that name.
//
// Names are read as properties and not from object.Name(): a pool built from a
// reference carries no inventory path, so Name() answers "resgroup-12", the check
// misses every time, and the create fails with "already exists" on every pass.
func resourcePoolNamed(ctx context.Context, root *object.ResourcePool, name string) (bool, error) {
	var props mo.ResourcePool
	if err := root.Properties(ctx, root.Reference(), []string{"resourcePool"}, &props); err != nil {
		return false, fmt.Errorf("ensure: child pools: %w", err)
	}
	pc := property.DefaultCollector(root.Client())
	refs := append([]vimtypes.ManagedObjectReference{root.Reference()}, props.ResourcePool...)
	for _, ref := range refs {
		var pool mo.ResourcePool
		if err := pc.RetrieveOne(ctx, ref, []string{"name"}, &pool); err != nil {
			return false, fmt.Errorf("ensure: name of resource pool %s: %w", ref.Value, err)
		}
		if pool.Name == name {
			return true, nil
		}
	}
	return false, nil
}

// configureCluster turns on DRS (fully automated) and HA without admission
// control, with the two advanced settings that stop HA warning on a nested
// cluster that has no redundant storage or network: the Ansible sets exactly these
// (addhosts_vcenter.yml:50-70).
func configureCluster(ctx context.Context, cluster *object.ClusterComputeResource) error {
	spec := clusterConfigSpec()
	task, err := cluster.Reconfigure(ctx, &spec, false)
	if err != nil {
		return fmt.Errorf("ensure: configure cluster %q: %w", cluster.Name(), err)
	}
	if err := task.Wait(ctx); err != nil {
		return fmt.Errorf("ensure: wait for cluster %q configuration: %w", cluster.Name(), err)
	}
	return nil
}

// clusterConfigSpec is the DRS/HA half of the cluster: what the Ansible set as
// vmware_cluster_drs and vmware_cluster_ha (addhosts_vcenter.yml:50-70). It is
// separate from the create so its intent can be asserted without a simulator
// that models every field, and so the create path stays the plain one vCenter
// insists on (enabling HA in the create spec is rejected).
func clusterConfigSpec() vimtypes.ClusterConfigSpecEx {
	return vimtypes.ClusterConfigSpecEx{
		DrsConfig: &vimtypes.ClusterDrsConfigInfo{
			Enabled:           vimtypes.NewBool(true),
			DefaultVmBehavior: vimtypes.DrsBehaviorFullyAutomated,
		},
		DasConfig: &vimtypes.ClusterDasConfigInfo{
			Enabled:                 vimtypes.NewBool(true),
			HostMonitoring:          string(vimtypes.ClusterDasConfigInfoServiceStateEnabled),
			AdmissionControlEnabled: vimtypes.NewBool(false),
			Option: []vimtypes.BaseOptionValue{
				&vimtypes.OptionValue{Key: "das.ignoreInsufficientHbDatastore", Value: "True"},
				&vimtypes.OptionValue{Key: "das.ignoreRedundantNetWarning", Value: "True"},
			},
		},
	}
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

	exists, err := resourcePoolNamed(ctx, root, name)
	if err != nil {
		return false, err
	}
	if exists {
		return false, nil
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
