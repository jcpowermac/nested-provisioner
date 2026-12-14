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
	"fmt"
	"net"
	"path"
	"sort"
	"strings"

	"github.com/jcpowermac/nested-provisioner/api/v1alpha1"
	"github.com/jcpowermac/nested-provisioner/internal/platform"
	"github.com/jcpowermac/nested-provisioner/internal/vsphere/ensure"
	vimtypes "github.com/vmware/govmomi/vim25/types"
)

// HostAddresses reads the nested host addresses out of status. The vms phase
// reported them; without them no host can be added to the nested vCenter.
func HostAddresses(env *v1alpha1.NestedEnvironment) map[string]string {
	out := make(map[string]string, len(env.Status.Objects))
	for _, o := range env.Status.Objects {
		if o.Kind != "VirtualMachine" || o.Address == "" {
			continue
		}
		// A link-local address is the guest's own fallback, not something to
		// register as a host: vSphere answers "host not found" for it, which hides
		// the real cause (no DHCP lease).
		if ip := net.ParseIP(o.Address); ip != nil && ip.IsLinkLocalUnicast() {
			continue
		}
		if strings.HasSuffix(o.Name, platform.VCenterVMSuffix) {
			continue
		}
		out[o.Name] = o.Address
	}
	return out
}

// DatastoreName is the nested datastore name for a host: Datastore-<host IP>,
// which is what the Ansible creates (create_datastore.yml:41).
func DatastoreName(hostAddress string) string {
	return "Datastore-" + hostAddress
}

// DatacenterPlans lists the datacenters to create.
func DatacenterPlans(top *platform.Topology) []string {
	return append([]string(nil), top.Datacenters...)
}

// ClusterPlans lists the clusters to create, one per distinct cluster.
type ClusterPlan struct {
	Datacenter string
	Name       string
	// FullPath is the inventory path, when the spec gave one.
	FullPath string
}

func ClusterPlans(top *platform.Topology) []ClusterPlan {
	seen := make(map[string]bool, len(top.Clusters))
	var out []ClusterPlan
	for i, cluster := range top.Clusters {
		if seen[cluster] {
			continue
		}
		seen[cluster] = true
		dc := ""
		if i < len(top.FailureDomains) {
			// Datacenters is deduplicated, so map by the failure domain itself.
			dc = top.DatacenterFor(top.FailureDomains[i])
		}
		out = append(out, ClusterPlan{Datacenter: dc, Name: path.Base(cluster), FullPath: cluster})
	}
	return out
}

// HostPlan is one host to add, with the cluster it belongs to.
type HostPlan struct {
	Datacenter    string
	Cluster       string
	Name          string
	Address       string
	FailureDomain string
}

// HostPlans pairs each host with its failure domain's placement and its address.
// A host with no address yet is reported with an empty Address, which is the
// caller's signal to requeue rather than add a host at 0.0.0.0.
func HostPlans(top *platform.Topology, addresses map[string]string) []HostPlan {
	byFD := top.HostsByFailureDomain()
	var out []HostPlan
	for i, fd := range top.FailureDomains {
		cluster := ""
		if i < len(top.Clusters) {
			cluster = path.Base(top.Clusters[i])
		}
		for _, host := range byFD[fd] {
			out = append(out, HostPlan{
				Datacenter:    top.DatacenterFor(fd),
				Cluster:       cluster,
				Name:          host,
				Address:       addresses[host],
				FailureDomain: fd,
			})
		}
	}
	return out
}

// DatastorePlan is one datastore to create on one host.
type DatastorePlan struct {
	Datacenter string
	Host       string
	Address    string
	Name       string
	// DeviceCTD selects the disk; it is the same path on every nested ESXi,
	// which is why the Ansible matches on it (create_datastore.yml:16-37).
	DeviceCTD string
	// DiskBytes is the size that host's disk was created at, from its own
	// sizing: it is the fallback that tells the datastore disk from the
	// appliance's boot disks.
	DiskBytes int64
}

// DatastorePlans lists one VMFS datastore per host.
func DatastorePlans(top *platform.Topology, addresses map[string]string, deviceCTD string) []DatastorePlan {
	var out []DatastorePlan
	for _, host := range top.Hosts {
		address := addresses[host]
		out = append(out, DatastorePlan{
			Datacenter: top.DatacenterFor(top.FailureDomainOf(host)),
			Host:       host,
			Address:    address,
			Name:       DatastoreName(address),
			DeviceCTD:  deviceCTD,
			DiskBytes:  int64(top.SizingFor(host).DiskGiB) * 1024 * 1024 * 1024,
		})
	}
	return out
}

// DvsPlan is one distributed switch.
type DvsPlan struct {
	Datacenter string
	Name       string
}

// DvsName is the switch name for a datacenter, as the Ansible names it:
// dvSwitch-nested-<datacenter> (dvs_hosts_vcenter.yml:28).
func DvsName(datacenter string) string {
	return "dvSwitch-nested-" + datacenter
}

// DvsPlans lists one switch per distinct datacenter.
func DvsPlans(top *platform.Topology) []DvsPlan {
	out := make([]DvsPlan, 0, len(top.Datacenters))
	for _, dc := range top.Datacenters {
		out = append(out, DvsPlan{Datacenter: dc, Name: DvsName(dc)})
	}
	return out
}

// PortGroupPlan is one portgroup on one switch.
type PortGroupPlan struct {
	Datacenter string
	Switch     string
	Name       string
}

// PortGroupPlans lists the portgroups the failure domains name.
func PortGroupPlans(top *platform.Topology) []PortGroupPlan {
	switches := DvsPlans(top)
	out := make([]PortGroupPlan, 0, len(switches)*len(top.Networks))
	for _, sw := range switches {
		for _, network := range top.Networks {
			out = append(out, PortGroupPlan{Datacenter: sw.Datacenter, Switch: sw.Name, Name: network})
		}
	}
	return out
}

// HostGroupPlan is one DRS host group: a failure domain's zone, holding that
// domain's hosts.
type HostGroupPlan struct {
	Datacenter string
	Cluster    string
	Name       string
	Hosts      []string
}

// HostGroupPlans lists the host groups, one per failure domain. The group name is
// the failure domain's zone name, which is what zoneAffinity refers to
// (host_groups.yml:12-40).
// HostGroupPlans lists the DRS host groups. The hosts are named by the nested
// vCenter, which knows them by the address they were added with, so the plan
// carries addresses; a host without one is left out rather than named wrongly.
func HostGroupPlans(top *platform.Topology, addresses map[string]string) []HostGroupPlan {
	byFD := top.HostsByFailureDomain()
	var out []HostGroupPlan
	for i, fd := range top.FailureDomains {
		cluster := ""
		if i < len(top.Clusters) {
			cluster = path.Base(top.Clusters[i])
		}
		hosts := make([]string, 0, len(byFD[fd]))
		for _, host := range byFD[fd] {
			if address := addresses[host]; address != "" {
				hosts = append(hosts, address)
				continue
			}
			hosts = append(hosts, host)
		}
		out = append(out, HostGroupPlan{
			Datacenter: top.DatacenterFor(fd),
			Cluster:    cluster,
			Name:       fd,
			Hosts:      hosts,
		})
	}
	return out
}

// ZoneRegionTags is the category/tag pair for one failure domain: the zone tag
// carries the failure domain's name, the region tag its datacenter
// (tagging.yml:40-90).
func ZoneRegionTags(fd string, top *platform.Topology) (zone, region string) {
	return ensure.FailureDomainTags(fd, top.DatacenterFor(fd))
}

// SortedKeys is a deterministic rendering helper for logs and tests.
func SortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func (p ClusterPlan) String() string {
	return fmt.Sprintf("%s/%s", p.Datacenter, p.Name)
}

// NasPlan is one host's mount of the shared datastore.
type NasPlan struct {
	Host    string
	Address string
	Mount   ensure.NasMountSpec
}

// SharedDatastorePlans lists one mount per host of the shared NFS export.
// Nil when there is nothing to share: no spec.sharedDatastore, or
// datastoreSharing is "Dedicated" — in both cases the per-host VMFS
// datastores are the storage (design Appendix A row 16).
func SharedDatastorePlans(top *platform.Topology, addresses map[string]string, env *v1alpha1.NestedEnvironment) []NasPlan {
	if env.Spec.DatastoreSharing == "Dedicated" || env.Spec.SharedDatastore == nil || env.Spec.SharedDatastore.NFS == nil {
		return nil
	}
	nfs := env.Spec.SharedDatastore.NFS
	mount := ensure.NasMountSpec{
		// The datastore name is the export path's last component: the name
		// ESXi would give the mount anyway, and what install-config references.
		Name:         path.Base(strings.TrimSuffix(nfs.Path, "/")),
		RemoteServer: nfs.Server,
		RemotePath:   nfs.Path,
		Type:         nfs.Type,
	}
	switch nfs.Access {
	case "ReadOnly":
		mount.AccessMode = string(vimtypes.HostMountModeReadOnly)
	default:
		mount.AccessMode = string(vimtypes.HostMountModeReadWrite)
	}
	out := make([]NasPlan, 0, len(top.Hosts))
	for _, host := range top.Hosts {
		out = append(out, NasPlan{Host: host, Address: addresses[host], Mount: mount})
	}
	return out
}
