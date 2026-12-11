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
	"sort"
	"strings"

	"github.com/vmware/govmomi/object"
)

// ownedVM is one VM found in the environment's folder, with the owner annotation
// it carries.
type ownedVM struct {
	name  string
	owner string
	ref   *object.VirtualMachine
}

// orphanHostVMs returns the VMs this environment owns that its spec no longer
// names. Removing a host from spec.hosts has to mean something: nothing else
// reads the folder looking for extras, and the GC sweep will not take these —
// the environment they are annotated with still exists, so its gate says "live".
//
// Two VMs are never returned. The appliance, which is <env>-vcenter and is torn
// down by its own phase. And anything this environment does not own: with no
// owner annotation it was not created here, and with another owner's it belongs
// to another job — a name is not proof of ownership (design §5.3).
func orphanHostVMs(found []ownedVM, desired []string, owner, appliance string) []ownedVM {
	want := make(map[string]bool, len(desired)+1)
	for _, name := range desired {
		want[name] = true
	}
	want[appliance] = true

	var out []ownedVM
	for _, vm := range found {
		if strings.TrimSpace(vm.owner) != owner {
			continue
		}
		if want[vm.name] {
			continue
		}
		out = append(out, vm)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}
