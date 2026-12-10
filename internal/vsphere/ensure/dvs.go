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

	dc, err := DatacenterByName(ctx, f, spec.Datacenter)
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
		if _, ok := existing.(*object.DistributedVirtualSwitch); !ok {
			return false, fmt.Errorf("ensure: object %q exists and is not a dvswitch", spec.Name)
		}
		return false, nil
	} else if !isNotFound(err) {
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
	createSpec := vimtypes.DVSCreateSpec{
		ConfigSpec: config,
		ProductInfo: &vimtypes.DistributedVirtualSwitchProductSpec{
			Name:            "DVS",
			Vendor:          "VMware, Inc.",
			Version:         dvsVersionOrDefault(spec.Version),
			Build:           "0",
			ForwardingClass: "Ethernet",
		},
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

	if _, err := DatacenterByName(ctx, f, spec.Datacenter); err != nil {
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
	} else if !isNotFound(err) {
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
