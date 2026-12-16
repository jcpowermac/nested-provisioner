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

package fabric

import (
	"context"
	"errors"
	"fmt"

	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/object"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/jcpowermac/nested-provisioner/api/v1alpha1"
	"github.com/jcpowermac/nested-provisioner/internal/controller"
	"github.com/jcpowermac/nested-provisioner/internal/platform"
	"github.com/jcpowermac/nested-provisioner/internal/vsphere"
	"github.com/jcpowermac/nested-provisioner/internal/vsphere/ensure"
)

// DefaultDeviceCTD is the disk the nested ESXi data disk lands on. The Ansible
// matches this controller:target:device because the canonical device name varies
// between ESXi builds (create_datastore.yml:16-37).
const DefaultDeviceCTD = "vmhba0:C0:T2:L0"

// VSphereFabric is the real Fabric: it plans from the topology, then calls the
// ensure functions over one cached connection to the nested vCenter.
//
// The nested vCenter's address and credentials come from status.vcenter, which
// the vcenter phase wrote after the appliance answered its API.
type VSphereFabric struct {
	// Client reads the credential Secret.
	Client client.Client
	// Cache holds the connection to the hosted (nested) vCenter.
	Cache *vsphere.Cache
	// HostUsername and HostPassword are the nested ESXi credentials. The Ansible
	// used root (addhosts_vcenter.yml:109).
	HostUsername string
	HostPassword string
	// DeviceCTD selects the VMFS disk; empty uses DefaultDeviceCTD.
	DeviceCTD string
	// DatastoreCreator builds a VMFSCreator for a host.
	DatastoreCreator func(ctx context.Context, f *find.Finder, hostAddress string) (ensure.VMFSCreator, error)
	// NasCreator builds a NasCreator for a host.
	NasCreator func(ctx context.Context, f *find.Finder, hostAddress string) (ensure.NasCreator, error)
	// TagAPI builds the vAPI tag surface for the nested vCenter; nil builds a
	// real one from the connection's REST client.
	TagAPI func(ctx context.Context, c *vsphere.Client) (ensure.TagAPI, error)
}

// EnsureDatacenters creates the nested datacenters.
func (f *VSphereFabric) EnsureDatacenters(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) ([]v1alpha1.ObservedObject, error) {
	c, err := f.connect(ctx, env)
	if err != nil {
		return nil, err
	}
	var objects []v1alpha1.ObservedObject
	for _, dc := range DatacenterPlans(top) {
		if _, err := ensure.EnsureDatacenter(ctx, c.Client, c.Finder(), dc); err != nil {
			return objects, err
		}
		objects = append(objects, Object("Datacenter", dc))
	}
	return objects, nil
}

// EnsureClusters creates the clusters and their resource pools.
func (f *VSphereFabric) EnsureClusters(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) ([]v1alpha1.ObservedObject, error) {
	c, err := f.connect(ctx, env)
	if err != nil {
		return nil, err
	}
	var objects []v1alpha1.ObservedObject
	for _, plan := range ClusterPlans(top) {
		if _, err := ensure.EnsureCluster(ctx, c.Client, c.Finder(), ensure.ClusterSpec{
			Datacenter:   plan.Datacenter,
			Name:         plan.Name,
			FullPath:     plan.FullPath,
			ResourcePool: ensure.ResourcePoolName,
		}); err != nil {
			return objects, err
		}
		objects = append(objects, Object("Cluster", plan.Name), Object("ResourcePool", ensure.ResourcePoolName))
	}
	return objects, nil
}

// EnsureHosts adds the nested ESXi hosts. A host without an address yet is
// reported as not ready rather than added at an empty address.
func (f *VSphereFabric) EnsureHosts(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) ([]v1alpha1.ObservedObject, error) {
	c, err := f.connect(ctx, env)
	if err != nil {
		return nil, err
	}
	password, err := f.hostPassword(ctx, env)
	if err != nil {
		return nil, err
	}
	var objects []v1alpha1.ObservedObject
	for _, plan := range HostPlans(top, HostAddresses(env)) {
		if plan.Address == "" {
			return objects, fmt.Errorf("%w: host %q has no address yet", ensure.ErrNotReady, plan.Name)
		}
		if _, err := ensure.EnsureHost(ctx, c.Client, c.Finder(), ensure.HostSpec{
			Datacenter: plan.Datacenter,
			Cluster:    plan.Cluster,
			Address:    plan.Address,
			Username:   f.hostUsername(),
			Password:   password,
			Name:       plan.Address,
		}); err != nil {
			return objects, err
		}
		objects = append(objects, Object("HostSystem", plan.Address))
	}
	return objects, nil
}

// HostAutoStartDefaults is the nested hosts' auto-start configuration
// (addhosts_vcenter.yml:121-129): the CI VMs run on these hosts, so they come
// back after a nested ESXi reboots without CI asking.
var HostAutoStartDefaults = ensure.AutoStartSpec{
	Enabled:          true,
	StartDelay:       100,
	StopAction:       "guestShutdown",
	WaitForHeartbeat: true,
}

// ManagementVmkernel is the vmkernel a nested host carries when it is added: on
// vSwitch0's "Management Network" portgroup, and the one the Ansible selects for
// vMotion (addhosts_vcenter.yml:178-190).
const ManagementVmkernel = "vmk0"

// EnsureHostConfig converges the per-host settings the datastore step depends on:
// the power policy, the auto-start defaults and a fresh HBA inventory.
//
// The Ansible does all three between adding the hosts and formatting their
// datastores (addhosts_vcenter.yml:115-145), and the rescan is the reason: a
// freshly added host can be missing the disk its data VMDK was attached as, so
// the datastore step would find nothing to format. It then enables vMotion and
// exits maintenance mode (addhosts_vcenter.yml:178-199), which is why both live
// here: a host left in maintenance runs no VMs, and every later step assumes it
// can.
func (f *VSphereFabric) EnsureHostConfig(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) ([]v1alpha1.ObservedObject, error) {
	c, err := f.connect(ctx, env)
	if err != nil {
		return nil, err
	}
	var objects []v1alpha1.ObservedObject
	for _, plan := range HostPlans(top, HostAddresses(env)) {
		if plan.Address == "" {
			return objects, fmt.Errorf("%w: host %q has no address yet", ensure.ErrNotReady, plan.Name)
		}
		finder, err := c.FinderAt(ctx, plan.Datacenter)
		if err != nil {
			return objects, err
		}
		host, err := ensure.HostSystemOf(ctx, finder, plan.Address)
		if err != nil {
			return objects, err
		}
		// vCenter serves none of these settings until the host has finished
		// connecting, which for a nested ESXi takes minutes.
		connected, err := ensure.HostConnected(ctx, host)
		if err != nil {
			return objects, err
		}
		if !connected {
			return objects, fmt.Errorf("%w: host %q", ensure.ErrNotReady, plan.Address)
		}

		if _, err := ensure.EnsurePowerPolicy(ctx, host, ensure.HighPerformance); err != nil {
			return objects, err
		}
		if _, err := ensure.EnsureHostAutoStart(ctx, host, HostAutoStartDefaults); err != nil {
			return objects, err
		}
		storage, err := host.ConfigManager().StorageSystem(ctx)
		if err != nil {
			return objects, fmt.Errorf("fabric: storage system of host %q: %w", plan.Address, err)
		}
		if err := ensure.RescanHba(ctx, storage); err != nil {
			return objects, err
		}
		// vMotion then maintenance, in the Ansible's order: the vmkernel has to
		// be selectable while the host is still the way it was added.
		if _, err := ensure.EnsureHostVmotion(ctx, host, ManagementVmkernel); err != nil {
			return objects, err
		}
		if _, err := ensure.EnsureHostNotInMaintenance(ctx, host); err != nil {
			return objects, err
		}
		objects = append(objects, Object("HostSystem", plan.Address))
	}
	return objects, nil
}

// EnsureDatastores creates one VMFS datastore per host.
func (f *VSphereFabric) EnsureDatastores(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) ([]v1alpha1.ObservedObject, error) {
	c, err := f.connect(ctx, env)
	if err != nil {
		return nil, err
	}
	if f.DatastoreCreator == nil {
		return nil, fmt.Errorf("fabric: no datastore creator configured")
	}
	var objects []v1alpha1.ObservedObject
	for _, plan := range DatastorePlans(top, HostAddresses(env), f.deviceCTD()) {
		if plan.Address == "" {
			return objects, fmt.Errorf("%w: datastore %q has no host address", ensure.ErrNotReady, plan.Name)
		}
		finder, err := c.FinderAt(ctx, plan.Datacenter)
		if err != nil {
			return objects, err
		}
		creator, err := f.DatastoreCreator(ctx, finder, plan.Address)
		if err != nil {
			return objects, err
		}
		if _, err := ensure.EnsureVmfsDatastore(ctx, creator, ensure.VMFSDatastoreSpec{
			Name: plan.Name,
			// A preference, not a requirement: see SelectDevice.
			DeviceCTD: plan.DeviceCTD,
			// That host's data disk. Anything smaller is an appliance boot disk
			// and must never be formatted.
			MinimumSizeBytes: plan.DiskBytes,
		}); err != nil {
			return objects, err
		}
		objects = append(objects, Object("Datastore", plan.Name))
	}
	return objects, nil
}

// EnsureSharedDatastore mounts the shared NFS export on every host. One
// ObservedObject for the whole environment, not one per host: status.objects
// is a map keyed by kind+name, and every host mounts the same name.
func (f *VSphereFabric) EnsureSharedDatastore(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) ([]v1alpha1.ObservedObject, error) {
	plans := SharedDatastorePlans(top, HostAddresses(env), env)
	if len(plans) == 0 {
		return nil, nil
	}
	c, err := f.connect(ctx, env)
	if err != nil {
		return nil, err
	}
	if f.NasCreator == nil {
		return nil, fmt.Errorf("fabric: no nas creator configured")
	}
	for _, plan := range plans {
		if plan.Address == "" {
			return nil, fmt.Errorf("%w: host %q has no address yet", ensure.ErrNotReady, plan.Host)
		}
		finder, err := c.FinderAt(ctx, top.DatacenterFor(top.FailureDomainOf(plan.Host)))
		if err != nil {
			return nil, err
		}
		creator, err := f.NasCreator(ctx, finder, plan.Address)
		if err != nil {
			return nil, err
		}
		if _, err := ensure.EnsureNfsDatastore(ctx, creator, plan.Mount); err != nil {
			return nil, err
		}
	}
	return []v1alpha1.ObservedObject{Object("Datastore", plans[0].Mount.Name)}, nil
}

// EnsureDvs creates the distributed switches.
func (f *VSphereFabric) EnsureDvs(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) ([]v1alpha1.ObservedObject, error) {
	c, err := f.connect(ctx, env)
	if err != nil {
		return nil, err
	}
	var objects []v1alpha1.ObservedObject
	for _, plan := range DvsPlans(top) {
		if _, err := ensure.EnsureDvs(ctx, c.Client, c.Finder(), ensure.DVSSpec{
			Datacenter: plan.Datacenter,
			Name:       plan.Name,
			MTU:        9000, // the failure domains assume jumbo frames
			// Not the Ansible's 6.6.0: a switch pinned that low advertises an
			// embeddedEsx 6.6 compatibility envelope and refuses our ESXi 8 hosts
			// with "A specified parameter was not correct: spec.vmwareSetting".
			// Empty asks the vCenter for its own default version.
			Version: "",
			Uplinks: 1,
		}); err != nil {
			return objects, err
		}
		objects = append(objects, Object("Dvs", plan.Name))
	}
	return objects, nil
}

// EnsureDvsHosts joins each host to its datacenter's distributed switch with
// vmnic1 as the uplink (dvs_hosts_vcenter.yml:40-52). The installer's failure
// domains place the VMs on that switch, so a host that is not a member has no
// network to place them on.
func (f *VSphereFabric) EnsureDvsHosts(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) ([]v1alpha1.ObservedObject, error) {
	c, err := f.connect(ctx, env)
	if err != nil {
		return nil, err
	}
	var objects []v1alpha1.ObservedObject
	for _, plan := range HostPlans(top, HostAddresses(env)) {
		if plan.Address == "" {
			return objects, fmt.Errorf("%w: host %q has no address yet", ensure.ErrNotReady, plan.Name)
		}
		finder, err := c.FinderAt(ctx, plan.Datacenter)
		if err != nil {
			return objects, err
		}
		host, err := ensure.HostSystemOf(ctx, finder, plan.Address)
		if err != nil {
			return objects, err
		}
		// A host still connecting has no proxy switch to add, and asking would
		// fail the whole reconcile for a host that is simply booting.
		connected, err := ensure.HostConnected(ctx, host)
		if err != nil {
			return objects, err
		}
		if !connected {
			return objects, fmt.Errorf("%w: host %q", ensure.ErrNotReady, plan.Address)
		}
		network, err := finder.Network(ctx, DvsName(plan.Datacenter))
		if err != nil {
			return objects, fmt.Errorf("fabric: dvswitch %q for host %q: %w", DvsName(plan.Datacenter), plan.Address, err)
		}
		dvs, ok := network.(*object.DistributedVirtualSwitch)
		if !ok {
			return objects, fmt.Errorf("fabric: %q is not a dvswitch", DvsName(plan.Datacenter))
		}
		if _, err := ensure.EnsureDvsHostMember(ctx, dvs, host, []string{ensure.UplinkPnic}); err != nil {
			return objects, err
		}
		objects = append(objects, Object("DvsHostMember", plan.Address))
	}
	return objects, nil
}

// EnsurePortGroups creates the portgroups the failure domains name.
func (f *VSphereFabric) EnsurePortGroups(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) ([]v1alpha1.ObservedObject, error) {
	c, err := f.connect(ctx, env)
	if err != nil {
		return nil, err
	}
	var objects []v1alpha1.ObservedObject
	for _, plan := range PortGroupPlans(top) {
		if _, err := ensure.EnsureDvsPortGroup(ctx, c.Client, c.Finder(), ensure.PortGroupSpec{
			Datacenter: plan.Datacenter,
			Switch:     plan.Switch,
			Name:       plan.Name,
			VLAN:       0, // the deployment network is untagged
			Ports:      120,
		}); err != nil {
			return objects, err
		}
		objects = append(objects, Object("PortGroup", plan.Name))
	}
	return objects, nil
}

// EnsureTags creates the zone and region tags and attaches them to the objects
// the installer's failure domains refer to.
func (f *VSphereFabric) EnsureTags(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) ([]v1alpha1.ObservedObject, error) {
	c, err := f.connect(ctx, env)
	if err != nil {
		return nil, err
	}
	buildTags := f.TagAPI
	if buildTags == nil {
		buildTags = func(_ context.Context, client *vsphere.Client) (ensure.TagAPI, error) {
			return ensure.NewVAPITags(client.REST)
		}
	}
	api, err := buildTags(ctx, c)
	if err != nil {
		return nil, err
	}

	var objects []v1alpha1.ObservedObject
	if _, _, err := ensure.EnsureTagCategory(ctx, api, ensure.CategorySpec{
		Name:            ensure.CategoryZone,
		Description:     "Zone tags",
		Cardinality:     "SINGLE",
		AssociableTypes: []string{"HostSystem", "ClusterComputeResource"},
	}); err != nil {
		return objects, err
	}
	if _, _, err := ensure.EnsureTagCategory(ctx, api, ensure.CategorySpec{
		Name:            ensure.CategoryRegion,
		Description:     "Region tags",
		Cardinality:     "SINGLE",
		AssociableTypes: []string{"Datacenter", "ClusterComputeResource"},
	}); err != nil {
		return objects, err
	}

	for _, fd := range top.FailureDomains {
		zone, region := ZoneRegionTags(fd, top)
		zoneTag, _, err := ensure.EnsureTag(ctx, api, ensure.CategoryZone, zone, "zone "+zone)
		if err != nil {
			return objects, err
		}
		regionTag, _, err := ensure.EnsureTag(ctx, api, ensure.CategoryRegion, region, "region "+region)
		if err != nil {
			return objects, err
		}
		objects = append(objects, Object("Tag", zone), Object("Tag", region))

		// The datacenter carries the region; the cluster carries both, which is
		// what the installer's failure-domain lookup reads.
		finder, err := c.FinderAt(ctx, top.DatacenterFor(fd))
		if err != nil {
			return objects, fmt.Errorf("fabric: datacenter %q for tags: %w", top.DatacenterFor(fd), err)
		}
		dc, err := finder.Datacenter(ctx, top.DatacenterFor(fd))
		if err != nil {
			return objects, fmt.Errorf("fabric: datacenter %q for tags: %w", top.DatacenterFor(fd), err)
		}
		if err := ensure.AttachTag(ctx, api, regionTag, dc); err != nil {
			return objects, err
		}
		if i, ok := clusterIndexFor(top, fd); ok {
			cluster, err := finder.ClusterComputeResource(ctx, top.Clusters[i])
			if err != nil {
				return objects, fmt.Errorf("fabric: cluster %q for tags: %w", top.Clusters[i], err)
			}
			if err := ensure.AttachTag(ctx, api, zoneTag, cluster); err != nil {
				return objects, err
			}
			if err := ensure.AttachTag(ctx, api, regionTag, cluster); err != nil {
				return objects, err
			}
		}
	}
	return objects, nil
}

// EnsureHostGroups creates the DRS host groups.
func (f *VSphereFabric) EnsureHostGroups(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) ([]v1alpha1.ObservedObject, error) {
	c, err := f.connect(ctx, env)
	if err != nil {
		return nil, err
	}
	var objects []v1alpha1.ObservedObject
	for _, plan := range HostGroupPlans(top, HostAddresses(env)) {
		if _, err := ensure.EnsureHostGroup(ctx, c.Client, c.Finder(), ensure.HostGroupSpec{
			Datacenter: plan.Datacenter,
			Cluster:    plan.Cluster,
			Name:       plan.Name,
			Hosts:      plan.Hosts,
		}); err != nil {
			return objects, err
		}
		objects = append(objects, Object("HostGroup", plan.Name))
	}
	return objects, nil
}

// DeleteStep removes one step's objects. The phase calls it in reverse order.
func (f *VSphereFabric) DeleteStep(ctx context.Context, env *v1alpha1.NestedEnvironment, scope *controller.DeleteScope, step string) error {
	c, err := f.connect(ctx, env)
	if err != nil {
		// The nested vCenter may already be gone, which is the goal.
		if errors.Is(err, errNoNestedVCenter) {
			return nil
		}
		return err
	}

	// Each lookup below is relative to a nested datacenter, so it takes its own
	// finder: the connection's shared finder is never pinned (design §14.2).
	var finder *find.Finder

	switch step {
	case "host groups":
		for _, plan := range HostGroupPlans(topOf(scope), nil) {
			if err := ensure.DeleteHostGroup(ctx, c.Client, c.Finder(), plan.Datacenter, plan.Cluster, plan.Name); err != nil {
				return err
			}
		}
	case "tags":
		// Tags are removed with the objects they are attached to; leaving them is
		// harmless and deleting a category detaches everything under it.
		return nil
	case "portgroups":
		for _, plan := range PortGroupPlans(topOf(scope)) {
			if finder, err = c.FinderAt(ctx, plan.Datacenter); err != nil {
				if ensure.IsNotFound(err) {
					continue // the datacenter is gone, so its portgroups are too
				}
				return err
			}
			if err := ensure.DeletePortGroup(ctx, c.Client, finder, plan.Name); err != nil {
				return err
			}
		}
	case "dvs host":
		// The reference removes the host members before it deletes the switch.
		for _, plan := range HostPlans(topOf(scope), HostAddresses(env)) {
			if plan.Address == "" {
				continue
			}
			if finder, err = c.FinderAt(ctx, plan.Datacenter); err != nil {
				if ensure.IsNotFound(err) {
					continue // the datacenter is gone, so its switch is too
				}
				return err
			}
			network, err := finder.Network(ctx, DvsName(plan.Datacenter))
			if err != nil {
				if ensure.IsNotFound(err) {
					continue // the switch is gone, so the host is not a member of it
				}
				return err
			}
			dvs, ok := network.(*object.DistributedVirtualSwitch)
			if !ok {
				continue
			}
			host, err := finder.HostSystem(ctx, plan.Address)
			if err != nil {
				if ensure.IsNotFound(err) {
					continue // a removed host is not a switch member either
				}
				return err
			}
			if err := ensure.DeleteDvsHostMember(ctx, dvs, host); err != nil {
				return err
			}
		}
	case "dvswitch":
		for _, plan := range DvsPlans(topOf(scope)) {
			if finder, err = c.FinderAt(ctx, plan.Datacenter); err != nil {
				if ensure.IsNotFound(err) {
					continue // the datacenter is gone, so its switch is too
				}
				return err
			}
			if err := ensure.DeleteDvs(ctx, c.Client, finder, plan.Name); err != nil {
				return err
			}
		}
	case "shared datastore":
		// The mount lives on the hosts, so removing the hosts removes it; the
		// export itself is never touched (design §8).
		return nil
	case "datastores":
		// Datastores live on the hosts, so removing the hosts removes them.
		return nil
	case "host config":
		// Host settings go with the host, which the next case removes.
		return nil
	case "hosts":
		for _, plan := range HostPlans(topOf(scope), HostAddresses(env)) {
			if plan.Address == "" {
				continue
			}
			if finder, err = c.FinderAt(ctx, plan.Datacenter); err != nil {
				if ensure.IsNotFound(err) {
					continue // the datacenter is gone, so its hosts are too
				}
				return err
			}
			if err := ensure.DeleteHost(ctx, c.Client, finder, plan.Address); err != nil {
				return err
			}
		}
	case "clusters":
		for _, plan := range ClusterPlans(topOf(scope)) {
			if err := ensure.DeleteCluster(ctx, c.Client, c.Finder(), plan.Datacenter, plan.Name, plan.FullPath); err != nil {
				return err
			}
		}
	case "datacenters":
		for _, dc := range DatacenterPlans(topOf(scope)) {
			if err := ensure.DeleteDatacenter(ctx, c.Client, c.Finder(), dc); err != nil {
				return err
			}
		}
		// The nested vCenter is ephemeral: the fabric is the last thing torn down
		// in it, so its client must not outlive the pass. Invalidate logs the
		// session out and stops the keepalive goroutine now instead of leaving
		// both for the cache TTL (design §14.10).
		cfg, err := f.nestedConfig(ctx, env)
		if err != nil {
			return err
		}
		f.Cache.Invalidate(cfg)
	}
	return nil
}

// errNoNestedVCenter means status.vcenter has not been written, so there is
// nothing in the nested vCenter to tear down.
var errNoNestedVCenter = errors.New("fabric: nested vCenter is not known")

// connect returns a client for the *nested* vCenter, from status.vcenter.
func (f *VSphereFabric) connect(ctx context.Context, env *v1alpha1.NestedEnvironment) (*vsphere.Client, error) {
	if f.Cache == nil {
		return nil, fmt.Errorf("fabric: no vCenter cache configured")
	}
	cfg, err := f.nestedConfig(ctx, env)
	if err != nil {
		return nil, err
	}
	return f.Cache.Get(ctx, cfg)
}

// nestedConfig is the connection to the *nested* vCenter: its address from
// status.vcenter, and the same administrator credential the appliance was
// configured with. Only the password comes from the Secret: its username is the
// *hosting* vCenter's, and the nested SSO admin is administrator@<domain>, with
// the domain VAppProperties configured (default vsphere.local).
func (f *VSphereFabric) nestedConfig(ctx context.Context, env *v1alpha1.NestedEnvironment) (vsphere.Config, error) {
	if env.Status.VCenter == nil || env.Status.VCenter.Address == "" {
		return vsphere.Config{}, errNoNestedVCenter
	}
	target, err := vsphere.ResolveFor(ctx, f.Client, env)
	if err != nil {
		return vsphere.Config{}, err
	}
	cfg := target.Config
	cfg.URL = "https://" + env.Status.VCenter.Address + "/sdk"
	domain := env.Spec.VCenter.Domain
	if domain == "" {
		domain = "vsphere.local"
	}
	cfg.Username = "administrator@" + domain
	return cfg, nil
}

func (f *VSphereFabric) hostUsername() string {
	if f.HostUsername != "" {
		return f.HostUsername
	}
	// The Ansible used root against the nested ESXi hosts.
	return "root"
}

// hostPassword is the nested ESXi root password. The hosts are deployed with the
// credential the environment's Secret holds (vms.OVFSpecFor sets
// guestinfo.password from it), so that is what they answer to; an explicit
// password, if one is configured, wins.
func (f *VSphereFabric) hostPassword(ctx context.Context, env *v1alpha1.NestedEnvironment) (string, error) {
	if f.HostPassword != "" {
		return f.HostPassword, nil
	}
	target, err := vsphere.ResolveFor(ctx, f.Client, env)
	if err != nil {
		return "", err
	}
	return target.Config.Password, nil
}

func (f *VSphereFabric) deviceCTD() string {
	if f.DeviceCTD != "" {
		return f.DeviceCTD
	}
	return DefaultDeviceCTD
}

func topOf(scope *controller.DeleteScope) *platform.Topology {
	if scope == nil || scope.Topology == nil {
		return &platform.Topology{}
	}
	return scope.Topology
}

func clusterIndexFor(top *platform.Topology, fd string) (int, bool) {
	for i, name := range top.FailureDomains {
		if name == fd && i < len(top.Clusters) {
			return i, true
		}
	}
	return 0, false
}

var _ Fabric = (*VSphereFabric)(nil)
