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

// HardwareVersionAtMost caps want at the newest virtual hardware version
// the given ESXi build supports as a guest. The hosting cluster's default can
// be newer — a vCenter 9 cluster defaults to vmx-22, which only an ESXi 9.0
// guest can run — and an over-versioned nested ESXi fails VMFS creation with
// nothing but "An error occurred during host configuration" (found live:
// 8.0u2 at vmx-22, vmkernel: "type [vmfs6] => Not supported"). An unparseable
// or empty ESXi version is advisory, as preflight already treats it, and caps
// nothing.
func HardwareVersionAtMost(want, esxi string) string {
	max, ok := maxHardwareVersionForESXi(esxi)
	if !ok {
		return want
	}
	w, wOK := vmxNumber(want)
	m, _ := vmxNumber(max)
	if wOK && w > m {
		return max
	}
	return want
}

// maxHardwareVersionForESXi maps an ESXi version to the hardware version it
// introduced — the newest it can run — per the compatibility table
// (virten.net/vmware/virtual-machine-hardware-versions, Broadcom KB 312100):
// vmx-22 is 9.0, vmx-21 is 8.0U2, vmx-20 is 8.0, vmx-19 is 7.0U2, vmx-18 is
// 7.0U1, vmx-17 is 7.0, vmx-15 is 6.7U2, vmx-14 is 6.7, vmx-13 is 6.5.
func maxHardwareVersionForESXi(esxi string) (string, bool) {
	s := strings.TrimSpace(esxi)
	if i := strings.IndexByte(s, '-'); i >= 0 {
		s = s[:i] // build metadata
	}
	end := 0
	for end < len(s) && (s[end] >= '0' && s[end] <= '9' || s[end] == '.') {
		end++
	}
	parts := strings.Split(strings.Trim(s[:end], "."), ".")
	if len(parts) == 0 || parts[0] == "" {
		return "", false
	}
	var nums []int
	for _, p := range parts {
		if p == "" {
			continue
		}
		n, err := strconv.Atoi(p)
		if err != nil {
			return "", false
		}
		nums = append(nums, n)
	}
	major, minor := nums[0], 0
	if len(nums) > 1 {
		minor = nums[1]
	}
	update := 0
	// The update suffix is not case stable: a real ESXi reports "8.0U2c" from the
	// host and "8.0u2" from the ISO, and both are the same build.
	if rest, ok := strings.CutPrefix(strings.ToLower(s[end:]), "u"); ok {
		digits := ""
		for _, r := range rest {
			if r < '0' || r > '9' {
				break
			}
			digits += string(r)
		}
		if digits != "" {
			update, _ = strconv.Atoi(digits)
		}
	}
	switch major {
	case 9:
		return "vmx-22", true
	case 8:
		if update >= 2 {
			return "vmx-21", true
		}
		return "vmx-20", true
	case 7:
		switch {
		case update >= 2:
			return "vmx-19", true
		case update == 1:
			return "vmx-18", true
		}
		return "vmx-17", true
	case 6:
		if minor < 7 {
			return "vmx-13", true
		}
		if update >= 2 {
			return "vmx-15", true
		}
		return "vmx-14", true
	}
	return "", false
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
