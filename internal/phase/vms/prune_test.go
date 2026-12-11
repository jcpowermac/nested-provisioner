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

package vms

import (
	"strings"
	"testing"
)

const testOwner = "np-live-2"

func TestOrphanHostVMs(t *testing.T) {
	for _, tc := range []struct {
		name    string
		found   []ownedVM
		desired []string
		want    []string
		notWant []string
	}{{
		name:    "a host the spec no longer names",
		found:   []ownedVM{{name: "np-live-2-3", owner: testOwner}},
		desired: []string{"np-live-2-1"},
		want:    []string{"np-live-2-3"},
	}, {
		name:    "the hosts the spec still names",
		found:   []ownedVM{{name: "np-live-2-1", owner: testOwner}},
		desired: []string{"np-live-2-1"},
	}, {
		name:    "the appliance, which is never a host",
		found:   []ownedVM{{name: "np-live-2-vcenter", owner: testOwner}},
		desired: []string{"np-live-2-1"},
	}, {
		name:    "a VM with no owner annotation",
		found:   []ownedVM{{name: "someone-elses", owner: ""}},
		desired: []string{"np-live-2-1"},
	}, {
		name:    "a VM another environment owns",
		found:   []ownedVM{{name: "np-live-3-1", owner: "np-live-3"}},
		desired: []string{"np-live-2-1"},
	}, {
		name: "everything at once, in name order",
		found: []ownedVM{
			{name: "np-live-2-9", owner: testOwner},
			{name: "np-live-2-1", owner: testOwner},
			{name: "np-live-2-vcenter", owner: testOwner},
			{name: "np-live-2-2", owner: testOwner},
		},
		desired: []string{"np-live-2-1"},
		want:    []string{"np-live-2-2", "np-live-2-9"},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			got := orphanHostVMs(tc.found, tc.desired, testOwner, testOwner+"-vcenter")
			names := make([]string, 0, len(got))
			for _, vm := range got {
				names = append(names, vm.name)
			}
			if strings.Join(names, ",") != strings.Join(tc.want, ",") {
				t.Errorf("orphans = %v, want %v", names, tc.want)
			}
		})
	}
}
