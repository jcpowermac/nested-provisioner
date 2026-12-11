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
