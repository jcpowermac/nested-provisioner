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

package vm

import (
	"testing"

	"github.com/vmware/govmomi/vim25/mo"
	vimtypes "github.com/vmware/govmomi/vim25/types"
)

// converged is what a host the spec already describes looks like in vCenter.
func converged() (mo.VirtualMachine, CloneSpec) {
	cores := int32(16)
	level := vimtypes.SharesLevelHigh
	enabled := true
	spec := CloneSpec{CPUs: 16, CoresPerSocket: 16, MemoryMiB: 65536, NestedHV: true}
	props := mo.VirtualMachine{ManagedEntity: mo.ManagedEntity{Name: "np-1"}}
	props.Config = &vimtypes.VirtualMachineConfigInfo{
		Version: HardwareVersion21,
		Hardware: vimtypes.VirtualHardware{
			NumCPU:            16,
			NumCoresPerSocket: &cores,
			MemoryMB:          65536,
		},
		CpuAllocation:    &vimtypes.ResourceAllocationInfo{Shares: &vimtypes.SharesInfo{Level: level}},
		MemoryAllocation: &vimtypes.ResourceAllocationInfo{Shares: &vimtypes.SharesInfo{Level: level}},
		NestedHVEnabled:  &enabled,
		ExtraConfig: []vimtypes.BaseOptionValue{
			&vimtypes.OptionValue{Key: "vvtd.enabled", Value: "TRUE"},
		},
	}
	return props, spec
}

func TestHardwareMatches(t *testing.T) {
	props, spec := converged()
	if len(hardwareDifferences(props, spec, true)) != 0 {
		t.Fatal("a converged host does not match: every pass would reconfigure it")
	}

	for _, tc := range []struct {
		name  string
		spoil func(*mo.VirtualMachine, *CloneSpec)
	}{{
		name:  "one more CPU than the VM has",
		spoil: func(_ *mo.VirtualMachine, s *CloneSpec) { s.CPUs = 24 },
	}, {
		name:  "different cores per socket",
		spoil: func(_ *mo.VirtualMachine, s *CloneSpec) { s.CoresPerSocket = 8 },
	}, {
		name:  "more memory",
		spoil: func(_ *mo.VirtualMachine, s *CloneSpec) { s.MemoryMiB = 131072 },
	}, {
		name:  "nested HV wanted but not set on the VM",
		spoil: func(p *mo.VirtualMachine, _ *CloneSpec) { p.Config.NestedHVEnabled = nil },
	}, {
		name: "nested HV set to false",
		spoil: func(p *mo.VirtualMachine, _ *CloneSpec) {
			off := false
			p.Config.NestedHVEnabled = &off
		},
	}, {
		name:  "vvtd missing from extraConfig",
		spoil: func(p *mo.VirtualMachine, _ *CloneSpec) { p.Config.ExtraConfig = nil },
	}, {
		name:  "an older hardware version",
		spoil: func(p *mo.VirtualMachine, _ *CloneSpec) { p.Config.Version = "vmx-19" },
	}, {
		name: "normal shares, not high",
		spoil: func(p *mo.VirtualMachine, _ *CloneSpec) {
			p.Config.CpuAllocation.Shares.Level = vimtypes.SharesLevelNormal
		},
	}, {
		name:  "no config at all, which is not a match",
		spoil: func(p *mo.VirtualMachine, _ *CloneSpec) { p.Config = nil },
	}} {
		t.Run(tc.name, func(t *testing.T) {
			props, spec := converged()
			tc.spoil(&props, &spec)
			if len(hardwareDifferences(props, spec, true)) == 0 {
				t.Error("hardwareMatches = true, want a reconfigure")
			}
		})
	}
}

func TestHardwareMatchesIgnoresNestedHVWhenNotAskedFor(t *testing.T) {
	props, spec := converged()
	spec.NestedHV = false
	props.Config.ExtraConfig = nil
	props.Config.NestedHVEnabled = nil
	if len(hardwareDifferences(props, spec, false)) != 0 {
		t.Error("differences reported for a spec that does not ask for nested HV")
	}
}

// The version comes from the target cluster, not from a constant: the fallback
// only applies when the caller resolved nothing.
func TestHardwareMatchesUsesTheResolvedVersion(t *testing.T) {
	props, spec := converged()
	spec.Version = "vmx-22"
	props.Config.Version = "vmx-22"
	if len(hardwareDifferences(props, spec, true)) != 0 {
		t.Error("a powered-off VM already at the resolved version counts as drift")
	}
	props.Config.Version = "vmx-21"
	if len(hardwareDifferences(props, spec, true)) == 0 {
		t.Error("a powered-off VM at the old pinned version does not count as drift")
	}
}

// A hardware version is a power-cycle operation: vSphere accepts the task on a
// running VM and leaves the version alone. Comparing it there would ask for a
// reconfigure on every pass forever, which is exactly what this diff exists to
// stop.
func TestHardwareMatchesIgnoresTheVersionOfARunningVM(t *testing.T) {
	props, spec := converged()
	props.Config.Version = "vmx-14"
	if len(hardwareDifferences(props, spec, false)) != 0 {
		t.Error("a powered-on VM with an older hardware version counts as drift, want no reconfigure")
	}
	if len(hardwareDifferences(props, spec, true)) == 0 {
		t.Error("a powered-off VM with an older hardware version does not count as drift, want an upgrade")
	}
}
