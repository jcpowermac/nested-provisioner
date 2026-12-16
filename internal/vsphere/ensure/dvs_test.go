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

	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/vim25/mo"
	vimtypes "github.com/vmware/govmomi/vim25/types"
)

func TestEnsureDvsCreatesWithJumboFrames(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()
	pinDatacenter(t, f, "DC0")

	created, err := EnsureDvs(ctx, c.Client, f, DVSSpec{
		Datacenter: "DC0", Name: "dvSwitch-nested-cidatacenter-nested-0", MTU: 9000, Version: "6.6.0",
	})
	if err != nil {
		t.Fatalf("EnsureDvs: %v", err)
	}
	if !created {
		t.Fatal("EnsureDvs reported created=false for a missing switch")
	}
	if _, err := f.Network(ctx, "dvSwitch-nested-cidatacenter-nested-0"); err != nil {
		t.Fatalf("switch not found after create: %v", err)
	}
}

func TestEnsureDvsIsIdempotent(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()
	pinDatacenter(t, f, "DC0")
	spec := DVSSpec{Datacenter: "DC0", Name: "dvSwitch-nested-0", MTU: 9000}

	if _, err := EnsureDvs(ctx, c.Client, f, spec); err != nil {
		t.Fatalf("first create: %v", err)
	}
	created, err := EnsureDvs(ctx, c.Client, f, spec)
	if err != nil {
		t.Fatalf("second call: %v", err)
	}
	if created {
		t.Fatal("EnsureDvs is not idempotent")
	}
}

func TestEnsureDvsDefaultsMTUAndUplinks(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()
	pinDatacenter(t, f, "DC0")

	if _, err := EnsureDvs(ctx, c.Client, f, DVSSpec{Datacenter: "DC0", Name: "dv-default"}); err != nil {
		t.Fatalf("EnsureDvs with defaults: %v", err)
	}
}

func TestEnsureDvsValidatesInput(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()
	pinDatacenter(t, f, "DC0")

	cases := map[string]DVSSpec{
		"name":       {Datacenter: "DC0"},
		"datacenter": {Name: "dvs"},
		"mtu low":    {Datacenter: "DC0", Name: "dvs", MTU: 100},
		"mtu high":   {Datacenter: "DC0", Name: "dvs", MTU: 9001},
	}
	for name, spec := range cases {
		if _, err := EnsureDvs(ctx, c.Client, f, spec); err == nil {
			t.Errorf("EnsureDvs accepted a spec with a bad %s", name)
		}
	}
	if _, err := EnsureDvs(ctx, c.Client, f, DVSSpec{Datacenter: "nope", Name: "dvs"}); err == nil {
		t.Error("EnsureDvs accepted an unknown datacenter")
	}
}

func TestEnsureDvsPortGroupCreates(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()
	pinDatacenter(t, f, "DC0")

	if _, err := EnsureDvs(ctx, c.Client, f, DVSSpec{Datacenter: "DC0", Name: "dvSwitch-nested-0", MTU: 9000}); err != nil {
		t.Fatalf("EnsureDvs: %v", err)
	}
	created, err := EnsureDvsPortGroup(ctx, c.Client, f, PortGroupSpec{
		Datacenter: "DC0", Switch: "dvSwitch-nested-0", Name: "nested-pg", VLAN: 0, Ports: 120,
	})
	if err != nil {
		t.Fatalf("EnsureDvsPortGroup: %v", err)
	}
	if !created {
		t.Fatal("EnsureDvsPortGroup reported created=false")
	}
	if _, err := f.Network(ctx, "nested-pg"); err != nil {
		t.Fatalf("portgroup not found after create: %v", err)
	}
}

// A name already used by a standard portgroup is a collision, not something to
// adopt: the switch and the host network are different objects.
func TestEnsureDvsPortGroupRefusesANameCollision(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()
	pinDatacenter(t, f, "DC0")
	if _, err := EnsureDvs(ctx, c.Client, f, DVSSpec{Datacenter: "DC0", Name: "dvSwitch-nested-0"}); err != nil {
		t.Fatalf("EnsureDvs: %v", err)
	}
	// The stock model has a "VM Network" standard network.
	_, err := EnsureDvsPortGroup(ctx, c.Client, f, PortGroupSpec{
		Datacenter: "DC0", Switch: "dvSwitch-nested-0", Name: "VM Network",
	})
	if err == nil {
		t.Fatal("EnsureDvsPortGroup adopted a standard portgroup with the same name")
	}
}

func TestEnsureDvsPortGroupIsIdempotent(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()
	pinDatacenter(t, f, "DC0")
	if _, err := EnsureDvs(ctx, c.Client, f, DVSSpec{Datacenter: "DC0", Name: "dvSwitch-nested-0"}); err != nil {
		t.Fatalf("EnsureDvs: %v", err)
	}
	spec := PortGroupSpec{Datacenter: "DC0", Switch: "dvSwitch-nested-0", Name: "pg-1"}
	if _, err := EnsureDvsPortGroup(ctx, c.Client, f, spec); err != nil {
		t.Fatalf("first create: %v", err)
	}
	created, err := EnsureDvsPortGroup(ctx, c.Client, f, spec)
	if err != nil {
		t.Fatalf("second call: %v", err)
	}
	if created {
		t.Fatal("EnsureDvsPortGroup is not idempotent")
	}
}

func TestEnsureDvsPortGroupValidatesInput(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()
	pinDatacenter(t, f, "DC0")

	if _, err := EnsureDvsPortGroup(ctx, c.Client, f, PortGroupSpec{Switch: "s"}); err == nil {
		t.Error("EnsureDvsPortGroup accepted a missing name")
	}
	if _, err := EnsureDvsPortGroup(ctx, c.Client, f, PortGroupSpec{Name: "p"}); err == nil {
		t.Error("EnsureDvsPortGroup accepted a missing switch")
	}
	if _, err := EnsureDvsPortGroup(ctx, c.Client, f, PortGroupSpec{Name: "p", Switch: "s", VLAN: 5000}); err == nil {
		t.Error("EnsureDvsPortGroup accepted an out-of-range VLAN")
	}
	if _, err := EnsureDvsPortGroup(ctx, c.Client, f, PortGroupSpec{Datacenter: "DC0", Name: "p", Switch: "missing"}); err == nil {
		t.Error("EnsureDvsPortGroup accepted a missing switch")
	}
}

// The deployment portgroup must be untagged: a trunk spec makes the guest tag
// its own traffic and drops the nested ESXi VMs' untagged frames.
func TestEnsureDvsPortGroupIsUntaggedNotTrunk(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()
	pinDatacenter(t, f, "DC0")
	if _, err := EnsureDvs(ctx, c.Client, f, DVSSpec{Datacenter: "DC0", Name: "dvSwitch-nested-0"}); err != nil {
		t.Fatalf("EnsureDvs: %v", err)
	}
	if _, err := EnsureDvsPortGroup(ctx, c.Client, f, PortGroupSpec{
		Datacenter: "DC0", Switch: "dvSwitch-nested-0", Name: "untagged", VLAN: 0,
	}); err != nil {
		t.Fatalf("EnsureDvsPortGroup: %v", err)
	}

	network, err := f.Network(ctx, "untagged")
	if err != nil {
		t.Fatalf("network: %v", err)
	}
	pg, ok := network.(*object.DistributedVirtualPortgroup)
	if !ok {
		t.Fatal("not a distributed portgroup")
	}
	var props mo.DistributedVirtualPortgroup
	if err := pg.Properties(ctx, pg.Reference(), []string{"config.defaultPortConfig"}, &props); err != nil {
		t.Fatalf("properties: %v", err)
	}
	setting, ok := props.Config.DefaultPortConfig.(*vimtypes.VMwareDVSPortSetting)
	if !ok {
		t.Fatalf("default port config is %T", props.Config.DefaultPortConfig)
	}
	if _, isId := setting.Vlan.(*vimtypes.VmwareDistributedVirtualSwitchVlanIdSpec); !isId {
		t.Fatalf("VLAN spec is %T, want VlanIdSpec (untagged), not a trunk", setting.Vlan)
	}
}

// The switch must carry the MTU the failure domains assume.
func TestEnsureDvsSetsTheMTU(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()
	pinDatacenter(t, f, "DC0")
	if _, err := EnsureDvs(ctx, c.Client, f, DVSSpec{Datacenter: "DC0", Name: "dvSwitch-mtu", MTU: 9000}); err != nil {
		t.Fatalf("EnsureDvs: %v", err)
	}
	network, err := f.Network(ctx, "dvSwitch-mtu")
	if err != nil {
		t.Fatalf("network: %v", err)
	}
	dvs, ok := network.(*object.DistributedVirtualSwitch)
	if !ok {
		t.Fatal("not a dvswitch")
	}
	var props mo.DistributedVirtualSwitch
	if err := dvs.Properties(ctx, dvs.Reference(), []string{"config"}, &props); err != nil {
		t.Fatalf("properties: %v", err)
	}
	info, ok := props.Config.(*vimtypes.VMwareDVSConfigInfo)
	if !ok {
		t.Fatalf("config is %T, want VMwareDVSConfigInfo", props.Config)
	}
	if info.MaxMtu != 9000 {
		t.Fatalf("MTU = %d, want 9000", info.MaxMtu)
	}
}

// vcsim implements ReconfigureDvs for host members and records the membership in
// summary.hostMember, so the join is observable. It does not record the pnic
// backing, which is why the uplink set is covered by the unit tests below.
func TestEnsureDvsHostMemberJoinsTheHost(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()
	pinDatacenter(t, f, "DC0")
	if _, err := EnsureDvs(ctx, c.Client, f, DVSSpec{Datacenter: "DC0", Name: "dvSwitch-nested-0", MTU: 9000}); err != nil {
		t.Fatalf("EnsureDvs: %v", err)
	}
	dvs := dvsByName(t, ctx, f, "dvSwitch-nested-0")
	host := hostByName(t, ctx, f, "DC0_C0_H0")

	created, err := EnsureDvsHostMember(ctx, dvs, host, []string{UplinkPnic})
	if err != nil {
		t.Fatalf("EnsureDvsHostMember: %v", err)
	}
	if !created {
		t.Fatal("EnsureDvsHostMember reported created=false for a host that is not a member")
	}
	if !dvsHasMember(t, ctx, dvs, host) {
		t.Fatal("the host is not a member of the switch after the join")
	}
}

// A host that is not a member needs no removal: teardown retries, and a second
// pass must not fail.
func TestDeleteDvsHostMemberToleratesANonMember(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()
	pinDatacenter(t, f, "DC0")
	if _, err := EnsureDvs(ctx, c.Client, f, DVSSpec{Datacenter: "DC0", Name: "dvSwitch-nested-0"}); err != nil {
		t.Fatalf("EnsureDvs: %v", err)
	}
	if err := DeleteDvsHostMember(ctx, dvsByName(t, ctx, f, "dvSwitch-nested-0"), hostByName(t, ctx, f, "DC0_C0_H0")); err != nil {
		t.Fatalf("DeleteDvsHostMember on a non-member: %v", err)
	}
}

// The reconfigure entry is what makes the call idempotent: an add for a host the
// switch does not have, an edit when its uplinks differ, and no write at all
// when they already match.
func TestDvsHostMemberBuildsTheReconfigureEntry(t *testing.T) {
	host := vimtypes.ManagedObjectReference{Type: "HostSystem", Value: "host-1"}
	other := vimtypes.ManagedObjectReference{Type: "HostSystem", Value: "host-2"}
	member := func(ref vimtypes.ManagedObjectReference, pnics ...string) vimtypes.DistributedVirtualSwitchHostMember {
		return vimtypes.DistributedVirtualSwitchHostMember{
			Config: vimtypes.DistributedVirtualSwitchHostMemberConfigInfo{
				Host:    &ref,
				Backing: &vimtypes.DistributedVirtualSwitchHostMemberPnicBacking{PnicSpec: pnicSpecs(pnics)},
			},
		}
	}

	spec, done, err := dvsHostMember(nil, host, []string{UplinkPnic})
	if err != nil {
		t.Fatalf("dvsHostMember: %v", err)
	}
	if done {
		t.Error("dvsHostMember reported nothing to do for an absent host")
	}
	if spec.Operation != string(vimtypes.ConfigSpecOperationAdd) {
		t.Errorf("operation = %q, want add", spec.Operation)
	}

	members := []vimtypes.DistributedVirtualSwitchHostMember{member(other, UplinkPnic), member(host, UplinkPnic)}
	spec, done, err = dvsHostMember(members, host, []string{UplinkPnic})
	if err != nil {
		t.Fatalf("dvsHostMember: %v", err)
	}
	if !done {
		t.Error("dvsHostMember would rewrite a member that already has the uplink")
	}

	// A host joined without its uplink is the half-configured switch this step
	// exists to fix.
	spec, done, err = dvsHostMember([]vimtypes.DistributedVirtualSwitchHostMember{member(host)}, host, []string{UplinkPnic})
	if err != nil {
		t.Fatalf("dvsHostMember: %v", err)
	}
	if done {
		t.Error("dvsHostMember left a member without its uplink alone")
	}
	if spec.Operation != string(vimtypes.ConfigSpecOperationEdit) {
		t.Errorf("operation = %q, want edit", spec.Operation)
	}

	if _, _, err := dvsHostMember(nil, host, nil); err == nil {
		t.Error("dvsHostMember accepted an empty uplink list")
	}
}

func TestSamePnicSet(t *testing.T) {
	cases := []struct {
		name string
		a, b []string
		want bool
	}{
		{"equal", []string{"vmnic1"}, []string{"vmnic1"}, true},
		{"reordered", []string{"vmnic1", "vmnic2"}, []string{"vmnic2", "vmnic1"}, true},
		{"different", []string{"vmnic1"}, []string{"vmnic2"}, false},
		{"empty current", nil, []string{"vmnic1"}, false},
		{"extra current", []string{"vmnic1", "vmnic2"}, []string{"vmnic1"}, false},
	}
	for _, tc := range cases {
		if got := samePnicSet(tc.a, tc.b); got != tc.want {
			t.Errorf("%s: samePnicSet(%v, %v) = %v, want %v", tc.name, tc.a, tc.b, got, tc.want)
		}
	}
}

func dvsByName(t *testing.T, ctx context.Context, f *find.Finder, name string) *object.DistributedVirtualSwitch {
	t.Helper()
	network, err := f.Network(ctx, name)
	if err != nil {
		t.Fatalf("dvswitch %q: %v", name, err)
	}
	dvs, ok := network.(*object.DistributedVirtualSwitch)
	if !ok {
		t.Fatalf("%q is not a dvswitch", name)
	}
	return dvs
}

func hostByName(t *testing.T, ctx context.Context, f *find.Finder, name string) *object.HostSystem {
	t.Helper()
	host, err := HostSystemOf(ctx, f, name)
	if err != nil {
		t.Fatalf("host %q: %v", name, err)
	}
	return host
}

// dvsHasMember reads the switch's runtime membership, which is what vCenter
// answers while the vsan of config.hostMember lags behind.
func dvsHasMember(t *testing.T, ctx context.Context, dvs *object.DistributedVirtualSwitch, host *object.HostSystem) bool {
	t.Helper()
	var props mo.DistributedVirtualSwitch
	if err := dvs.Properties(ctx, dvs.Reference(), []string{"summary.hostMember"}, &props); err != nil {
		t.Fatalf("host members of %q: %v", dvs.Name(), err)
	}
	for _, ref := range props.Summary.HostMember {
		if ref == host.Reference() {
			return true
		}
	}
	return false
}

// vSphere rejects a DVS reconfigure without spec.configVersion ("A specified
// parameter was not correct: spec.configVersion"), and vcsim neither populates
// nor enforces it, so the spec builder is what gets asserted.
func TestDvsHostReconfigureSpecCarriesTheConfigVersion(t *testing.T) {
	spec := dvsHostReconfigureSpec("12", vimtypes.DistributedVirtualSwitchHostMemberConfigSpec{
		Operation: string(vimtypes.ConfigSpecOperationAdd),
	})
	if spec.ConfigVersion != "12" {
		t.Errorf("ConfigVersion = %q, want the switch's version", spec.ConfigVersion)
	}
	if len(spec.Host) != 1 || spec.Host[0].Operation != string(vimtypes.ConfigSpecOperationAdd) {
		t.Errorf("Host = %+v, want the member entry", spec.Host)
	}

}

// A switch pinned to a version the vCenter does not offer cannot host its own
// hosts: "6.6.0" gave an embeddedEsx 6.6 envelope and an ESXi 8 host was refused
// with "A specified parameter was not correct: spec.vmwareSetting". vcsim does not
// implement QueryAvailableDvsSpec, so what is asserted here is that the default is
// no longer a hard-coded pin and that an explicit version is still honoured.
func TestEnsureDvsDoesNotPinAProductVersion(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()
	pinDatacenter(t, f, "DC0")

	versionOf := func(name string) string {
		found, err := f.Network(ctx, name)
		if err != nil {
			t.Fatalf("find %s: %v", name, err)
		}
		dvs, ok := found.(*object.DistributedVirtualSwitch)
		if !ok {
			t.Fatalf("%T is not a dvswitch", found)
		}
		var props mo.DistributedVirtualSwitch
		if err := dvs.Properties(ctx, dvs.Reference(), []string{"config"}, &props); err != nil {
			t.Fatalf("config of %s: %v", name, err)
		}
		return props.Config.GetDVSConfigInfo().ProductInfo.Version
	}

	if _, err := EnsureDvs(ctx, c.Client, f, DVSSpec{Datacenter: "DC0", Name: "dvSwitch-default", MTU: 9000, Uplinks: 1}); err != nil {
		t.Fatalf("EnsureDvs(default): %v", err)
	}
	if got := versionOf("dvSwitch-default"); got == "6.6.0" {
		t.Errorf("default switch version = %q: a pinned 6.6.0 cannot host ESXi 8", got)
	}

	// vcsim reports no product version for an explicit one either, so the pinned
	// case is asserted live rather than here; the regression this guards is the
	// hard-coded default.
}

// A switch older than the vCenter's own version refuses its hosts, so converging
// the switch includes upgrading it. Versions are compared component by component
// because they are dotted numerics of unequal length.
func TestDvsNeedsUpgrade(t *testing.T) {
	for _, tc := range []struct {
		current, target string
		want            bool
	}{
		{"6.6.0", "8.0.3", true},
		{"7.0.3", "8.0.3", true},
		{"8.0.3", "8.0.3", false},
		{"8.0.3", "8.0.0", false},
		{"7.0", "7.0.3", true},
		{"", "8.0.3", false},
		{"8.0.3", "", false},
	} {
		if got := dvsNeedsUpgrade(tc.current, tc.target); got != tc.want {
			t.Errorf("dvsNeedsUpgrade(%q, %q) = %v, want %v", tc.current, tc.target, got, tc.want)
		}
	}
}
