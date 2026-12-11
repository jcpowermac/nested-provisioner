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
	"github.com/vmware/govmomi/vim25/mo"
	vimtypes "github.com/vmware/govmomi/vim25/types"
)

// ClusterHardwareVersion is the hardware version the target cluster would use by
// default, which is the highest the hosting ESXi hosts and vCenter support.
//
// It is asked for rather than pinned because a pinned constant is a guess about
// someone else's environment. The Ansible pinned 21, and on a vCenter 9 cluster
// the hosts were deployed at 14 and then asked to become 21 on every pass — a
// version the environment had never been able to give them.
func ClusterHardwareVersion(ctx context.Context, f *find.Finder, cluster string) (string, error) {
	obj, err := f.ClusterComputeResource(ctx, cluster)
	if err != nil {
		return "", fmt.Errorf("ensure: cluster %q: %w", cluster, err)
	}
	var cr mo.ComputeResource
	if err := obj.Properties(ctx, obj.Reference(), []string{"environmentBrowser"}, &cr); err != nil {
		return "", fmt.Errorf("ensure: environment browser of %q: %w", cluster, err)
	}
	if cr.EnvironmentBrowser == nil {
		return "", fmt.Errorf("ensure: cluster %q reports no environment browser", cluster)
	}
	descriptors, err := object.NewEnvironmentBrowser(obj.Client(), *cr.EnvironmentBrowser).
		QueryConfigOptionDescriptor(ctx)
	if err != nil {
		return "", fmt.Errorf("ensure: config options of %q: %w", cluster, err)
	}
	return pickHardwareVersion(descriptors)
}

// pickHardwareVersion prefers the descriptor vCenter flags as the cluster's
// default, which is the one it applies when a caller names none, and falls back
// to the highest vmx-N it will create.
func pickHardwareVersion(descriptors []vimtypes.VirtualMachineConfigOptionDescriptor) (string, error) {
	best, bestNumber := "", -1
	for _, d := range descriptors {
		if !d.CreateSupported {
			continue
		}
		if d.DefaultConfigOption {
			return d.Key, nil
		}
		if n, ok := vmxNumber(d.Key); ok && n > bestNumber {
			best, bestNumber = d.Key, n
		}
	}
	if best == "" {
		return "", fmt.Errorf("ensure: no creatable hardware version reported")
	}
	return best, nil
}

// vmxNumber reads the N of "vmx-N". A descriptor key that is not that shape is
// not a version this can order, so it is ignored rather than guessed at.
func vmxNumber(key string) (int, bool) {
	rest, ok := strings.CutPrefix(key, "vmx-")
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(rest)
	if err != nil {
		return 0, false
	}
	return n, true
}
