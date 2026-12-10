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
	"sort"
	"strings"
)

// VMFSVersion is the VMFS generation the Ansible formats
// (create_datastore.yml:42 sets vmfs_version 6).
const VMFSVersion = "6"

// VMFSDevice is one candidate disk on a nested host.
type VMFSDevice struct {
	// CanonicalName is the device path vSphere reports, e.g. "t10.ATA_____...".
	CanonicalName string
	// DeviceCTD is the controller:target:device list, e.g. ["vmhba0:C0:T2:L0"].
	DeviceCTD []string
	// SizeBytes is the device size.
	SizeBytes int64
}

// VMFSCreator creates a VMFS datastore and reports the datastores that already
// exist. It is an interface because vcsim cannot create a VMFS datastore: the
// logic below is tested with a fake, and the real implementation is a thin
// adapter over HostDatastoreSystem.
type VMFSCreator interface {
	// Datastores lists existing datastore names on the host.
	Datastores(ctx context.Context) ([]string, error)
	// CandidateDisks lists the host's unmounted disks.
	CandidateDisks(ctx context.Context) ([]VMFSDevice, error)
	// DatastoreOnDevice returns the datastore already using this device, or ""
	// when the device is free. It exists so a shared or reused LUN is never
	// formatted a second time.
	DatastoreOnDevice(ctx context.Context, canonicalName string) (string, error)
	// CreateVMFS creates a VMFS datastore with this name on this device.
	CreateVMFS(ctx context.Context, name, canonicalName string) error
}

// VMFSDatastoreSpec is one nested datastore to converge.
type VMFSDatastoreSpec struct {
	// Name is the datastore name. The Ansible names it Datastore-<host IP>
	// (create_datastore.yml:41), which is why the phase records host addresses.
	Name string
	// DeviceCTD selects the disk by controller:target:device. The Ansible matches
	// "vmhba0:C0:T2:L0" (create_datastore.yml:16-37) because the canonical name
	// differs between ESXi builds.
	DeviceCTD string
	// MinimumSizeBytes, when set, rejects a device smaller than this rather than
	// creating a datastore too small for the nested VMs.
	MinimumSizeBytes int64
}

// EnsureVmfsDatastore converges a VMFS datastore on one host.
//
// It is deliberately picky about the device: creating a datastore on the wrong
// disk destroys data, and the Ansible's device_ctd match exists for exactly that
// reason.
func EnsureVmfsDatastore(ctx context.Context, creator VMFSCreator, spec VMFSDatastoreSpec) (bool, error) {
	if creator == nil {
		return false, fmt.Errorf("ensure: no datastore creator configured")
	}
	if strings.TrimSpace(spec.Name) == "" {
		return false, fmt.Errorf("ensure: datastore name is required")
	}
	if strings.TrimSpace(spec.DeviceCTD) == "" {
		return false, fmt.Errorf("ensure: datastore %q needs a device CTD to select the disk", spec.Name)
	}

	existing, err := creator.Datastores(ctx)
	if err != nil {
		return false, fmt.Errorf("ensure: list datastores: %w", err)
	}
	for _, name := range existing {
		if name == spec.Name {
			return false, nil
		}
	}

	devices, err := creator.CandidateDisks(ctx)
	if err != nil {
		return false, fmt.Errorf("ensure: list disks for %q: %w", spec.Name, err)
	}
	device, err := SelectDevice(devices, spec.DeviceCTD, spec.MinimumSizeBytes)
	if err != nil {
		return false, fmt.Errorf("ensure: datastore %q: %w", spec.Name, err)
	}

	// Formatting a device that already backs a datastore destroys it.
	using, err := creator.DatastoreOnDevice(ctx, device.CanonicalName)
	if err != nil {
		return false, fmt.Errorf("ensure: check device %q for %q: %w", device.CanonicalName, spec.Name, err)
	}
	if using != "" {
		return false, fmt.Errorf("ensure: device %q already backs datastore %q; refusing to format it for %q",
			device.CanonicalName, using, spec.Name)
	}

	if err := creator.CreateVMFS(ctx, spec.Name, device.CanonicalName); err != nil {
		return false, fmt.Errorf("ensure: create datastore %q on %q: %w", spec.Name, device.CanonicalName, err)
	}
	return true, nil
}

// SelectDevice picks the single device whose CTD matches. Zero matches and
// ambiguous matches are both errors: guessing would format the wrong disk.
func SelectDevice(devices []VMFSDevice, ctd string, minimumSizeBytes int64) (VMFSDevice, error) {
	var matches []VMFSDevice
	for _, d := range devices {
		for _, candidate := range d.DeviceCTD {
			if strings.EqualFold(candidate, ctd) {
				matches = append(matches, d)
				break
			}
		}
	}

	switch len(matches) {
	case 0:
		return VMFSDevice{}, fmt.Errorf("no disk matches device %q (candidates: %s)", ctd, describeDevices(devices))
	case 1:
		if minimumSizeBytes > 0 && matches[0].SizeBytes < minimumSizeBytes {
			return VMFSDevice{}, fmt.Errorf("disk %q is %d bytes, smaller than the required %d",
				matches[0].CanonicalName, matches[0].SizeBytes, minimumSizeBytes)
		}
		return matches[0], nil
	default:
		names := make([]string, 0, len(matches))
		for _, d := range matches {
			names = append(names, d.CanonicalName)
		}
		sort.Strings(names)
		return VMFSDevice{}, fmt.Errorf("device %q is ambiguous: %s", ctd, strings.Join(names, ", "))
	}
}

func describeDevices(devices []VMFSDevice) string {
	if len(devices) == 0 {
		return "none"
	}
	names := make([]string, 0, len(devices))
	for _, d := range devices {
		names = append(names, fmt.Sprintf("%s[%s]", d.CanonicalName, strings.Join(d.DeviceCTD, " ")))
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}
