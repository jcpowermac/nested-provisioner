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
	"testing"

	vimtypes "github.com/vmware/govmomi/vim25/types"
)

func descriptor(key string, create, def bool) vimtypes.VirtualMachineConfigOptionDescriptor {
	return vimtypes.VirtualMachineConfigOptionDescriptor{Key: key, CreateSupported: create, DefaultConfigOption: def}
}

func TestPickHardwareVersion(t *testing.T) {
	for _, tc := range []struct {
		name        string
		descriptors []vimtypes.VirtualMachineConfigOptionDescriptor
		want        string
		wantErr     bool
	}{{
		name: "the version vCenter flags as default",
		descriptors: []vimtypes.VirtualMachineConfigOptionDescriptor{
			descriptor("vmx-21", true, false),
			descriptor("vmx-20", true, true),
		},
		want: "vmx-20",
	}, {
		name: "no default flagged: the highest it will create",
		descriptors: []vimtypes.VirtualMachineConfigOptionDescriptor{
			descriptor("vmx-14", true, false),
			descriptor("vmx-22", true, false),
			descriptor("vmx-9", true, false),
		},
		want: "vmx-22",
	}, {
		name: "a version it cannot create is not a candidate",
		descriptors: []vimtypes.VirtualMachineConfigOptionDescriptor{
			descriptor("vmx-22", false, false),
			descriptor("vmx-19", true, false),
		},
		want: "vmx-19",
	}, {
		name: "a default it cannot create is skipped",
		descriptors: []vimtypes.VirtualMachineConfigOptionDescriptor{
			descriptor("vmx-22", false, true),
			descriptor("vmx-19", true, false),
		},
		want: "vmx-19",
	}, {
		name: "keys that are not vmx-N cannot be ordered",
		descriptors: []vimtypes.VirtualMachineConfigOptionDescriptor{
			descriptor("something-else", true, false),
			descriptor("vmx-17", true, false),
		},
		want: "vmx-17",
	}, {
		name:        "nothing creatable",
		descriptors: []vimtypes.VirtualMachineConfigOptionDescriptor{descriptor("vmx-22", false, true)},
		wantErr:     true,
	}, {
		name:    "empty",
		wantErr: true,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := pickHardwareVersion(tc.descriptors)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("pickHardwareVersion = %q, want an error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("pickHardwareVersion: %v", err)
			}
			if got != tc.want {
				t.Errorf("pickHardwareVersion = %q, want %q", got, tc.want)
			}
		})
	}
}

// The live finding that drove this: a vCenter 9 cluster defaults its hosts to
// vmx-22, which only an ESXi 9.0 guest can run; the 8.0u2 nested guest
// deployed at 22 failed VMFS creation with nothing but "An error occurred
// during host configuration" (vmkernel: "type [vmfs6] => Not supported"). The
// guest's own build is the ceiling, and the cluster's default is only a wish.
func TestHardwareVersionAtMost(t *testing.T) {
	cases := []struct {
		want, esxi, expect string
	}{
		// The live case: cluster 22, guest 8.0u2c -> 21, its maximum.
		{"vmx-22", "8.0u2c", "vmx-21"},
		{"vmx-21", "8.0u2c", "vmx-21"},
		{"vmx-20", "8.0", "vmx-20"},
		{"vmx-22", "8.0u1", "vmx-20"},
		{"vmx-22", "9.0.1", "vmx-22"},
		{"vmx-22", "7.0u3q", "vmx-19"},
		{"vmx-19", "7.0", "vmx-17"},
		{"vmx-22", "6.7u2", "vmx-15"},
		// An unparseable or empty version is advisory, as preflight already
		// treats it: it caps nothing.
		{"vmx-22", "", "vmx-22"},
		{"vmx-22", "banana", "vmx-22"},
		// Build metadata is ignored.
		{"vmx-22", "8.0u2c-23825572", "vmx-21"},
		// The update suffix is not case stable: vsphere reports "8.0U3" where an
		// ISO name says "8.0u3", and both are the same build.
		{"vmx-22", "8.0U2c", "vmx-21"},
		{"vmx-22", "8.0U3", "vmx-21"},
		{"vmx-19", "7.0U1", "vmx-18"},
		{"vmx-22", "6.7U2", "vmx-15"},
	}
	for _, c := range cases {
		if got := HardwareVersionAtMost(c.want, c.esxi); got != c.expect {
			t.Errorf("HardwareVersionAtMost(%q, %q) = %q, want %q", c.want, c.esxi, got, c.expect)
		}
	}
}
