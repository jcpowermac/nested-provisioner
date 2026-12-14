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
	"testing"

	"github.com/jcpowermac/nested-provisioner/api/v1alpha1"
	"github.com/jcpowermac/nested-provisioner/internal/platform"
)

// The planners are pure functions from topology and status to the specs the
// ensure functions take. They are tested here because the vSphere calls they feed
// cannot be exercised without a nested vCenter.
func TestHostAddressesReadsStatus(t *testing.T) {
	e, _ := env()
	e.Status.Objects = []v1alpha1.ObservedObject{
		{Kind: "VirtualMachine", Name: "ci-op-abc-1-1", Address: "10.0.0.11"},
		{Kind: "VirtualMachine", Name: "ci-op-abc-1-2"},                             // no address yet
		{Kind: "VirtualMachine", Name: "ci-op-abc-1-vcenter", Address: "10.0.0.99"}, // not a host
		{Kind: "Datacenter", Name: "cidatacenter-nested-0", Address: "10.0.0.1"},    // not a VM
	}

	got := HostAddresses(e)
	if len(got) != 1 {
		t.Fatalf("HostAddresses = %v, want only the addressed host", got)
	}
	if got["ci-op-abc-1-1"] != "10.0.0.11" {
		t.Errorf("host address = %q", got["ci-op-abc-1-1"])
	}
	if _, ok := got["ci-op-abc-1-vcenter"]; ok {
		t.Error("the vCenter appliance was reported as a host")
	}
}

func TestDatastoreName(t *testing.T) {
	if got := DatastoreName("10.0.0.11"); got != "Datastore-10.0.0.11" {
		t.Errorf("DatastoreName = %q, want Datastore-10.0.0.11", got)
	}
}

func TestDatacenterPlans(t *testing.T) {
	_, top := env()
	got := DatacenterPlans(top)
	if len(got) != 1 || got[0] != "cidatacenter-nested-0" {
		t.Fatalf("DatacenterPlans = %v, want one shared datacenter", got)
	}
}

// Two failure domains sharing a cluster must produce one cluster plan, not two:
// a second CreateCluster would collide.
func TestClusterPlansDeduplicates(t *testing.T) {
	_, top := env()
	got := ClusterPlans(top)
	if len(got) != 1 {
		t.Fatalf("ClusterPlans = %v, want one", got)
	}
	if got[0].Name != "cicluster-nested-0" {
		t.Errorf("cluster name = %q", got[0].Name)
	}
	if got[0].Datacenter != "cidatacenter-nested-0" {
		t.Errorf("cluster datacenter = %q, want the failure domain's datacenter", got[0].Datacenter)
	}
}

func TestHostPlansPairPlacementAndAddress(t *testing.T) {
	_, top := env()
	addresses := map[string]string{top.Hosts[0]: "10.0.0.11"}

	got := HostPlans(top, addresses)
	if len(got) != len(top.Hosts) {
		t.Fatalf("HostPlans = %d, want %d", len(got), len(top.Hosts))
	}
	if got[0].Address != "10.0.0.11" {
		t.Errorf("host address = %q", got[0].Address)
	}
	if got[0].Cluster != "cicluster-nested-0" {
		t.Errorf("host cluster = %q", got[0].Cluster)
	}
	if got[0].Datacenter != "cidatacenter-nested-0" {
		t.Errorf("host datacenter = %q", got[0].Datacenter)
	}
	// A host with no address yet keeps an empty one: the caller requeues rather
	// than adding a host at 0.0.0.0.
	if got[1].Address != "" {
		t.Errorf("second host address = %q, want empty", got[1].Address)
	}
}

func TestDatastorePlansOnePerHost(t *testing.T) {
	_, top := env()
	addresses := map[string]string{top.Hosts[0]: "10.0.0.11"}
	got := DatastorePlans(top, addresses, "vmhba0:C0:T2:L0")

	if len(got) != len(top.Hosts) {
		t.Fatalf("DatastorePlans = %d, want one per host", len(got))
	}
	if got[0].Name != "Datastore-10.0.0.11" {
		t.Errorf("datastore name = %q", got[0].Name)
	}
	if got[0].DeviceCTD != "vmhba0:C0:T2:L0" {
		t.Errorf("device CTD = %q", got[0].DeviceCTD)
	}
	if got[0].Datacenter != "cidatacenter-nested-0" {
		t.Errorf("datastore datacenter = %q", got[0].Datacenter)
	}
}

// A host's datastore disk is that host's own diskGiB: two hosts in one
// environment may be sized differently, so one shared size would format the
// wrong device on one of them.
func TestDatastorePlansUseEachHostDiskSize(t *testing.T) {
	e, _ := env()
	e.Spec.Hosts[1].Sizing = &v1alpha1.Sizing{CPUs: 8, MemoryMiB: 16384, DiskGiB: 2048}
	top, err := platform.Derive(e)
	if err != nil {
		t.Fatalf("Derive: %v", err)
	}

	got := DatastorePlans(top, nil, "vmhba0:C0:T2:L0")
	if len(got) != 2 {
		t.Fatalf("DatastorePlans = %d, want one per host", len(got))
	}
	const gib = int64(1024 * 1024 * 1024)
	for i, want := range []int64{1024 * gib, 2048 * gib} {
		if got[i].DiskBytes != want {
			t.Errorf("host %q DiskBytes = %d, want %d", got[i].Host, got[i].DiskBytes, want)
		}
	}
}

func TestDvsPlansOnePerDatacenter(t *testing.T) {
	_, top := env()
	got := DvsPlans(top)
	if len(got) != 1 {
		t.Fatalf("DvsPlans = %v, want one per datacenter", got)
	}
	if got[0].Name != "dvSwitch-nested-cidatacenter-nested-0" {
		t.Fatalf("switch name = %q, want the Ansible's dvSwitch-nested-<datacenter>", got[0].Name)
	}
}

func TestPortGroupPlansCrossSwitchAndNetwork(t *testing.T) {
	_, top := env()
	got := PortGroupPlans(top)
	if len(got) != 1 {
		t.Fatalf("PortGroupPlans = %v", got)
	}
	if got[0].Name != "VM Network" || got[0].Switch != "dvSwitch-nested-cidatacenter-nested-0" {
		t.Errorf("portgroup plan = %+v", got[0])
	}
}

func TestHostGroupPlansMatchFailureDomains(t *testing.T) {
	_, top := env()
	got := HostGroupPlans(top, nil)

	if len(got) != len(top.FailureDomains) {
		t.Fatalf("HostGroupPlans = %d, want one per failure domain", len(got))
	}
	// The group name is the zone name the installer's zoneAffinity refers to.
	if got[0].Name != "zone-1" {
		t.Errorf("group name = %q, want the failure domain name", got[0].Name)
	}
	if len(got[0].Hosts) != 1 || got[0].Hosts[0] != top.Hosts[0] {
		t.Errorf("group hosts = %v, want that failure domain's hosts", got[0].Hosts)
	}

	// The nested vCenter knows the host by the address it was added with, so a
	// group that names the VM instead makes vSphere answer "host not found".
	got = HostGroupPlans(top, map[string]string{top.Hosts[0]: "10.0.0.5"})
	if got[0].Hosts[0] != "10.0.0.5" {
		t.Errorf("group hosts = %v, want the host's address", got[0].Hosts)
	}
}

func TestZoneRegionTags(t *testing.T) {
	_, top := env()
	zone, region := ZoneRegionTags("zone-1", top)
	if zone != "zone-1" || region != "cidatacenter-nested-0" {
		t.Fatalf("zone/region = %q/%q", zone, region)
	}
}

// The shared datastore is one mount per host of the same export, derived from
// the spec; nothing to share, no plans (Appendix A row 16).
func TestSharedDatastorePlans(t *testing.T) {
	e, top := env()
	addresses := map[string]string{"np-live-1": "10.0.0.1", "np-live-2": "10.0.0.2"}
	e.Spec.DatastoreSharing = "Shared"
	e.Spec.SharedDatastore = &v1alpha1.SharedDatastoreSpec{NFS: &v1alpha1.NFSSpec{
		Server: "fsf-dal1003h-fz.adn.networklayer.com",
		Path:   "/DSW02SEV2284482_22/data01",
	}}

	plans := SharedDatastorePlans(top, addresses, e)
	if len(plans) != len(top.Hosts) {
		t.Fatalf("plans = %d, want one per host (%d)", len(plans), len(top.Hosts))
	}
	for i, plan := range plans {
		if plan.Host != top.Hosts[i] || plan.Address != addresses[plan.Host] {
			t.Errorf("plan %d = %+v, want host %q with its address", i, plan, top.Hosts[i])
		}
		m := plan.Mount
		if m.Name != "data01" {
			t.Errorf("mount name = %q, want the export path's last component", m.Name)
		}
		if m.RemoteServer != "fsf-dal1003h-fz.adn.networklayer.com" || m.RemotePath != "/DSW02SEV2284482_22/data01" {
			t.Errorf("mount = %+v", m)
		}
		if m.Type != "" {
			t.Errorf("the plan should not default the protocol; EnsureNfsDatastore does: %+v", m)
		}
		if m.AccessMode != "readWrite" {
			t.Errorf("default access mode = %q, want readwrite", m.AccessMode)
		}
	}

	e.Spec.SharedDatastore.NFS.Access = "ReadOnly"
	if m := SharedDatastorePlans(top, addresses, e)[0].Mount; m.AccessMode != "readOnly" {
		t.Errorf("ReadOnly became %q", m.AccessMode)
	}

	e.Spec.DatastoreSharing = "Dedicated"
	if plans := SharedDatastorePlans(top, addresses, e); plans != nil {
		t.Error("Dedicated still produced shared datastore plans")
	}
	e.Spec.DatastoreSharing = "Shared"
	e.Spec.SharedDatastore = nil
	if plans := SharedDatastorePlans(top, addresses, e); plans != nil {
		t.Error("no spec.sharedDatastore still produced plans")
	}
}
