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
	"strconv"
	"strings"

	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/soap"
	vimtypes "github.com/vmware/govmomi/vim25/types"
)

// DVSSpec is the nested distributed switch the installer's failure domains need.
type DVSSpec struct {
	// Datacenter is the nested datacenter to create it in.
	Datacenter string
	// Name is the switch name: dvSwitch-nested-<datacenter> in the Ansible.
	Name string
	// MTU is the switch MTU. The installer's failure domains assume jumbo
	// frames, and the Ansible sets 9000 (dvs_hosts_vcenter.yml:28).
	MTU int32
	// Version is the DVS version, e.g. "6.6.0" (dvs_hosts_vcenter.yml:27).
	Version string
	// Uplinks is how many uplink ports to create.
	Uplinks int32
}

// PortGroupSpec is one portgroup on a nested distributed switch.
type PortGroupSpec struct {
	// Datacenter and Switch locate the switch.
	Datacenter string
	Switch     string
	// Name is the portgroup name.
	Name string
	// VLAN is the VLAN id; 0 means no VLAN tagging, which is what the Ansible
	// creates for the deployment network (dvs_hosts_vcenter.yml:60-70).
	VLAN int32
	// Ports is the number of static ports.
	Ports int32
	// Uplink marks this as the switch's uplink portgroup.
	Uplink bool
}

// EnsureDvs converges the nested distributed switch.
func EnsureDvs(ctx context.Context, rt soap.RoundTripper, f *find.Finder, spec DVSSpec) (bool, error) {
	if strings.TrimSpace(spec.Name) == "" {
		return false, fmt.Errorf("ensure: dvswitch name is required")
	}
	if strings.TrimSpace(spec.Datacenter) == "" {
		return false, fmt.Errorf("ensure: datacenter is required for dvswitch %q", spec.Name)
	}
	// 1500 is the vSphere default; anything below it is a typo, anything at or
	// above is a choice. Reject only the impossible so the MTU is never silently
	// applied as 0 (which vSphere rejects with an unhelpful error).
	if spec.MTU == 0 {
		spec.MTU = 1500
	}
	if spec.MTU < 1280 || spec.MTU > 9000 {
		return false, fmt.Errorf("ensure: dvswitch %q has an out-of-range MTU %d", spec.Name, spec.MTU)
	}
	if spec.Uplinks == 0 {
		spec.Uplinks = 1
	}

	f, dc, err := finderAt(ctx, rt, spec.Datacenter)
	if err != nil {
		return false, fmt.Errorf("ensure: datacenter %q: %w", spec.Datacenter, err)
	}
	folders, err := dc.Folders(ctx)
	if err != nil {
		return false, fmt.Errorf("ensure: folders of %q: %w", spec.Datacenter, err)
	}

	// A portgroup or switch with the name is found through the network finder:
	// govmomi v0.56 exposes no DistributedVirtualSwitch finder method.
	if existing, err := f.Network(ctx, spec.Name); err == nil {
		dvs, ok := existing.(*object.DistributedVirtualSwitch)
		if !ok {
			return false, fmt.Errorf("ensure: object %q exists and is not a dvswitch", spec.Name)
		}
		// A switch whose product version is older than the one the vCenter offers
		// refuses to take its own hosts: a 6.6 switch advertises an embeddedEsx 6.6
		// compatibility envelope and an ESXi 8 host is rejected with
		// "A specified parameter was not correct: spec.vmwareSetting". Upgrading it
		// is part of converging the switch, not a manual step.
		upgraded, err := upgradeDvsIfStale(ctx, rt, dvs, spec.Version)
		if err != nil {
			return false, err
		}
		return upgraded, nil
	} else if !IsNotFound(err) {
		return false, fmt.Errorf("ensure: look up dvswitch %q: %w", spec.Name, err)
	}

	uplinks := make([]string, 0, spec.Uplinks)
	for i := int32(0); i < spec.Uplinks; i++ {
		uplinks = append(uplinks, fmt.Sprintf("Uplink %d", i+1))
	}
	config := &vimtypes.VMwareDVSConfigSpec{
		DVSConfigSpec: vimtypes.DVSConfigSpec{
			Name: spec.Name,
			// DVSConfigSpec has no uplink-count field: the uplinks exist because
			// the port policy names them.
			UplinkPortPolicy: &vimtypes.DVSNameArrayUplinkPortPolicy{UplinkPortName: uplinks},
		},
		MaxMtu: spec.MTU,
	}
	// ProductInfo is deliberately NOT hand-built. govc's dvs.create — the reference
	// implementation — sets at most Version and normally leaves even that empty,
	// because the API says: "If you do not specify this property, the Server will
	// use the latest version". A partially populated product spec (Name/Vendor/
	// Version but no Build or BundleId) produces a switch that reports the right
	// version and refuses host membership with "A specified parameter was not
	// correct: spec.vmwareSetting" — govmomi #2119 is the same wall. Send it only
	// when the caller asked for a specific version.
	createSpec := vimtypes.DVSCreateSpec{ConfigSpec: config}
	if version := strings.TrimSpace(spec.Version); version != "" {
		createSpec.ProductInfo = &vimtypes.DistributedVirtualSwitchProductSpec{Version: version}
	}

	task, err := folders.NetworkFolder.CreateDVS(ctx, createSpec)
	if err != nil {
		if isAlreadyExists(err) {
			return false, nil
		}
		return false, fmt.Errorf("ensure: create dvswitch %q: %w", spec.Name, err)
	}
	if err := task.Wait(ctx); err != nil {
		return false, fmt.Errorf("ensure: wait for dvswitch %q: %w", spec.Name, err)
	}
	return true, nil
}

// portgroupOnSwitch reports whether the portgroup belongs to this switch.
func portgroupOnSwitch(ctx context.Context, pg *object.DistributedVirtualPortgroup, dvs *object.DistributedVirtualSwitch) bool {
	var props mo.DistributedVirtualPortgroup
	if err := pg.Properties(ctx, pg.Reference(), []string{"config.distributedVirtualSwitch"}, &props); err != nil {
		return false
	}
	return props.Config.DistributedVirtualSwitch != nil && *props.Config.DistributedVirtualSwitch == dvs.Reference()
}

// UplinkPnic is the physical NIC a nested host joins the distributed switch
// with: the clones get two vmxnet3 adapters, and the switch takes the second
// (dvs_hosts_vcenter.yml:40-52).
const UplinkPnic = "vmnic1"

// EnsureDvsHostMember joins a host to a distributed switch with the given
// physical NICs as uplinks, converging the uplink set when the host is already a
// member.
func EnsureDvsHostMember(ctx context.Context, dvs *object.DistributedVirtualSwitch, host *object.HostSystem, pnics []string) (bool, error) {
	members, configVersion, err := dvsHostMembers(ctx, dvs)
	if err != nil {
		return false, err
	}
	member, done, err := dvsHostMember(members, host.Reference(), pnics)
	if err != nil {
		return false, fmt.Errorf("ensure: host %q on dvswitch %q: %w", host.Name(), dvs.Name(), err)
	}
	if done {
		return false, nil
	}
	task, err := dvs.Reconfigure(ctx, dvsHostReconfigureSpec(configVersion, member))
	if err != nil {
		return false, fmt.Errorf("ensure: join host %q to dvswitch %q: %w", host.Name(), dvs.Name(), err)
	}
	if err := task.Wait(ctx); err != nil {
		return false, fmt.Errorf("ensure: wait for host %q to join dvswitch %q: %w", host.Name(), dvs.Name(), err)
	}
	return true, nil
}

// dvsHostReconfigureSpec is the body of a host-membership change. The config
// version comes off the switch: vSphere uses it for optimistic concurrency and
// rejects the spec with "A specified parameter was not correct:
// spec.configVersion" when it is missing, which vcsim does not enforce.
func dvsHostReconfigureSpec(configVersion string, member vimtypes.DistributedVirtualSwitchHostMemberConfigSpec) *vimtypes.DVSConfigSpec {
	return &vimtypes.DVSConfigSpec{
		ConfigVersion: configVersion,
		Host:          []vimtypes.DistributedVirtualSwitchHostMemberConfigSpec{member},
	}
}

// dvsHostMembers reads the switch's host members and its config version. The
// version goes back on every reconfigure: vSphere uses it for optimistic
// concurrency and rejects the spec with "A specified parameter was not correct:
// spec.configVersion" when it is absent. vcsim does not enforce that, so only a
// real vCenter surfaces the omission.
func dvsHostMembers(ctx context.Context, dvs *object.DistributedVirtualSwitch) ([]vimtypes.DistributedVirtualSwitchHostMember, string, error) {
	var props mo.DistributedVirtualSwitch
	if err := dvs.Properties(ctx, dvs.Reference(), []string{"config"}, &props); err != nil {
		return nil, "", fmt.Errorf("ensure: host members of dvswitch %q: %w", dvs.Name(), err)
	}
	if props.Config == nil {
		return nil, "", nil
	}
	info := props.Config.GetDVSConfigInfo()
	return info.Host, info.ConfigVersion, nil
}

// dvsHostMember builds the reconfigure entry for one host: an add when the
// switch does not have it, an edit when it has it with other uplinks. done
// reports the switch already has the host with exactly these uplinks, so
// reconfiguring would be a write with no effect.
func dvsHostMember(members []vimtypes.DistributedVirtualSwitchHostMember, host vimtypes.ManagedObjectReference, pnics []string) (vimtypes.DistributedVirtualSwitchHostMemberConfigSpec, bool, error) {
	if len(pnics) == 0 {
		return vimtypes.DistributedVirtualSwitchHostMemberConfigSpec{}, false, fmt.Errorf("at least one uplink physical NIC is required")
	}
	spec := vimtypes.DistributedVirtualSwitchHostMemberConfigSpec{
		Operation: string(vimtypes.ConfigSpecOperationAdd),
		Host:      host,
		Backing:   &vimtypes.DistributedVirtualSwitchHostMemberPnicBacking{PnicSpec: pnicSpecs(pnics)},
	}
	for _, member := range members {
		if member.Config.Host == nil || *member.Config.Host != host {
			continue
		}
		if samePnicSet(hostMemberPnics(member.Config.Backing), pnics) {
			return spec, true, nil
		}
		spec.Operation = string(vimtypes.ConfigSpecOperationEdit)
	}
	return spec, false, nil
}

// pnicSpecs turns uplink NIC names into the proxy switch's backing entries.
func pnicSpecs(pnics []string) []vimtypes.DistributedVirtualSwitchHostMemberPnicSpec {
	out := make([]vimtypes.DistributedVirtualSwitchHostMemberPnicSpec, 0, len(pnics))
	for _, pnic := range pnics {
		out = append(out, vimtypes.DistributedVirtualSwitchHostMemberPnicSpec{PnicDevice: pnic})
	}
	return out
}

// hostMemberPnics is the physical NICs backing one host member's proxy switch.
func hostMemberPnics(backing vimtypes.BaseDistributedVirtualSwitchHostMemberBacking) []string {
	pnic, ok := backing.(*vimtypes.DistributedVirtualSwitchHostMemberPnicBacking)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(pnic.PnicSpec))
	for _, spec := range pnic.PnicSpec {
		out = append(out, spec.PnicDevice)
	}
	return out
}

// samePnicSet reports whether two uplink lists name the same physical NICs.
func samePnicSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	want := make(map[string]bool, len(b))
	for _, pnic := range b {
		want[pnic] = true
	}
	for _, pnic := range a {
		if !want[pnic] {
			return false
		}
	}
	return true
}

// upgradeDvsIfStale brings an existing switch up to the version this vCenter
// offers. It reports whether it changed anything.
func upgradeDvsIfStale(ctx context.Context, rt soap.RoundTripper, dvs *object.DistributedVirtualSwitch, wanted string) (bool, error) {
	target := wanted
	if strings.TrimSpace(target) == "" {
		target = defaultDvsVersion(ctx, rt)
	}
	if target == "" {
		return false, nil
	}
	var props mo.DistributedVirtualSwitch
	if err := dvs.Properties(ctx, dvs.Reference(), []string{"config"}, &props); err != nil {
		return false, fmt.Errorf("ensure: config of dvswitch %q: %w", dvs.Name(), err)
	}
	if props.Config == nil {
		return false, nil
	}
	current := props.Config.GetDVSConfigInfo().ProductInfo.Version
	if !dvsNeedsUpgrade(current, target) {
		return false, nil
	}
	client, ok := rt.(*vim25.Client)
	if !ok {
		return false, fmt.Errorf("ensure: cannot upgrade dvswitch %q: no vSphere client", dvs.Name())
	}
	res, err := methods.PerformDvsProductSpecOperation_Task(ctx, client, &vimtypes.PerformDvsProductSpecOperation_Task{
		This:        dvs.Reference(),
		Operation:   string(vimtypes.DistributedVirtualSwitchProductSpecOperationTypeUpgrade),
		ProductSpec: &vimtypes.DistributedVirtualSwitchProductSpec{Version: target},
	})
	if err != nil {
		return false, fmt.Errorf("ensure: upgrade dvswitch %q to %s: %w", dvs.Name(), target, err)
	}
	if err := object.NewTask(client, res.Returnval).Wait(ctx); err != nil {
		return false, fmt.Errorf("ensure: wait for dvswitch %q upgrade to %s: %w", dvs.Name(), target, err)
	}
	return true, nil
}

// dvsNeedsUpgrade reports whether the switch is older than the version offered.
// Versions are dotted numerics of unequal length ("7.0" vs "7.0.3"), so they are
// compared component by component.
func dvsNeedsUpgrade(current, target string) bool {
	if strings.TrimSpace(current) == "" || strings.TrimSpace(target) == "" {
		return false
	}
	if current == target {
		return false
	}
	a := strings.Split(current, ".")
	b := strings.Split(target, ".")
	for i := 0; i < len(a) && i < len(b); i++ {
		x, errA := strconv.Atoi(a[i])
		y, errB := strconv.Atoi(b[i])
		if errA != nil || errB != nil {
			return false
		}
		if x != y {
			return x < y
		}
	}
	return len(a) < len(b)
}

// defaultDvsVersion asks the vCenter for the switch version it offers by default,
// so the switch can host the ESXi builds this vCenter manages. Anything that goes
// wrong leaves the field empty, which vCenter reads as "its own default" — better
// than pinning a version that cannot host our hosts.
func defaultDvsVersion(ctx context.Context, rt soap.RoundTripper) string {
	client, ok := rt.(*vim25.Client)
	if !ok || client.ServiceContent.DvSwitchManager == nil {
		return ""
	}
	res, err := methods.QueryAvailableDvsSpec(ctx, client,
		&vimtypes.QueryAvailableDvsSpec{This: *client.ServiceContent.DvSwitchManager})
	if err != nil || len(res.Returnval) == 0 {
		return ""
	}
	// The recommended version is the last one vCenter lists; prefer an explicit
	// default flag when the vCenter marks one.
	for i := len(res.Returnval) - 1; i >= 0; i-- {
		if res.Returnval[i].Version != "" {
			return res.Returnval[i].Version
		}
	}
	return ""
}

func dvsVersionOrDefault(v string) string {
	if strings.TrimSpace(v) == "" {
		return "6.6.0"
	}
	return v
}

// EnsureDvsPortGroup converges a portgroup on a nested distributed switch.
func EnsureDvsPortGroup(ctx context.Context, rt soap.RoundTripper, f *find.Finder, spec PortGroupSpec) (bool, error) {
	if strings.TrimSpace(spec.Name) == "" {
		return false, fmt.Errorf("ensure: portgroup name is required")
	}
	if strings.TrimSpace(spec.Switch) == "" {
		return false, fmt.Errorf("ensure: switch is required for portgroup %q", spec.Name)
	}
	if spec.Ports == 0 {
		spec.Ports = 120 // the Ansible creates 120 static ports
	}
	if spec.VLAN < 0 || spec.VLAN > 4094 {
		return false, fmt.Errorf("ensure: portgroup %q has an out-of-range VLAN %d", spec.Name, spec.VLAN)
	}

	f, _, err := finderAt(ctx, rt, spec.Datacenter)
	if err != nil {
		return false, fmt.Errorf("ensure: datacenter %q: %w", spec.Datacenter, err)
	}

	network, err := f.Network(ctx, spec.Switch)
	if err != nil {
		return false, fmt.Errorf("ensure: dvswitch %q: %w", spec.Switch, err)
	}
	dvs, ok := network.(*object.DistributedVirtualSwitch)
	if !ok {
		return false, fmt.Errorf("ensure: %q is not a dvswitch", spec.Switch)
	}

	// Existing portgroups are compared, not recreated, and only if they hang off
	// *this* switch: a same-named portgroup on another switch or a standard
	// vSwitch is a collision, not something to adopt.
	if existing, err := f.Network(ctx, spec.Name); err == nil {
		pg, ok := existing.(*object.DistributedVirtualPortgroup)
		if !ok {
			return false, fmt.Errorf("ensure: object %q exists and is not a distributed portgroup", spec.Name)
		}
		if !portgroupOnSwitch(ctx, pg, dvs) {
			return false, fmt.Errorf("ensure: portgroup %q exists on a different switch", spec.Name)
		}
		return false, nil
	} else if !IsNotFound(err) {
		return false, fmt.Errorf("ensure: look up portgroup %q: %w", spec.Name, err)
	}

	// A VlanIdSpec, not a trunk spec: trunk mode makes the *guest* tag its own
	// traffic, and a nested ESXi VM sending untagged frames on such a portgroup
	// has them dropped. VLAN 0 in a VlanIdSpec means untagged, which is what the
	// Ansible creates for the deployment network.
	vlan := &vimtypes.VmwareDistributedVirtualSwitchVlanIdSpec{VlanId: spec.VLAN}
	backing := vimtypes.DVPortgroupConfigSpec{
		Name:     spec.Name,
		NumPorts: spec.Ports,
		Type:     string(vimtypes.DistributedVirtualPortgroupPortgroupTypeEarlyBinding),
		DefaultPortConfig: &vimtypes.VMwareDVSPortSetting{
			Vlan: vlan,
		},
	}

	task, err := dvs.AddPortgroup(ctx, []vimtypes.DVPortgroupConfigSpec{backing})
	if err != nil {
		if isAlreadyExists(err) {
			return false, nil
		}
		return false, fmt.Errorf("ensure: create portgroup %q on %q: %w", spec.Name, spec.Switch, err)
	}
	if err := task.Wait(ctx); err != nil {
		return false, fmt.Errorf("ensure: wait for portgroup %q: %w", spec.Name, err)
	}
	return true, nil
}
