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
	vimtypes "github.com/vmware/govmomi/vim25/types"
)

// HostVMFSCreator is the real VMFSCreator for one host: it reads the host's own
// storage inventory and formats a VMFS datastore through its datastore system.
//
// This is the one part of the fabric that vcsim cannot exercise (it has no VMFS
// handler), so the selection and idempotency logic is tested through the
// VMFSCreator fake and only the calls below need the leased run.
type HostVMFSCreator struct {
	host      *object.HostSystem
	storage   *object.HostStorageSystem
	datastore *object.HostDatastoreSystem
}

// NewHostVMFSCreator resolves a host by address and returns its creator.
func NewHostVMFSCreator(ctx context.Context, f *find.Finder, hostAddress string) (*HostVMFSCreator, error) {
	host, err := f.HostSystem(ctx, hostAddress)
	if err != nil {
		return nil, fmt.Errorf("ensure: host %q: %w", hostAddress, err)
	}
	storage, err := host.ConfigManager().StorageSystem(ctx)
	if err != nil {
		return nil, fmt.Errorf("ensure: storage system of %q: %w", hostAddress, err)
	}
	datastoreSystem, err := host.ConfigManager().DatastoreSystem(ctx)
	if err != nil {
		return nil, fmt.Errorf("ensure: datastore system of %q: %w", hostAddress, err)
	}
	return &HostVMFSCreator{host: host, storage: storage, datastore: datastoreSystem}, nil
}

// Datastores lists the datastore names mounted on this host.
func (c *HostVMFSCreator) Datastores(ctx context.Context) ([]string, error) {
	datastores, err := c.hostDatastores(ctx)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(datastores))
	for _, ds := range datastores {
		name, err := ds.ObjectName(ctx)
		if err != nil {
			return nil, fmt.Errorf("ensure: name of a datastore on %q: %w", c.host.Name(), err)
		}
		names = append(names, name)
	}
	return names, nil
}

// CandidateDisks lists the host's local disks, with the identifiers vSphere can
// match on. The Ansible matched a controller:target:device string; ESXi also
// reports that in the disk's display name and device path, so all three are
// offered as candidates and SelectDevice matches case-insensitively.
func (c *HostVMFSCreator) CandidateDisks(ctx context.Context) ([]VMFSDevice, error) {
	var props mo.HostStorageSystem
	if err := c.storage.Properties(ctx, c.storage.Reference(), []string{"storageDeviceInfo"}, &props); err != nil {
		return nil, fmt.Errorf("ensure: storage devices of %q: %w", c.host.Name(), err)
	}
	if props.StorageDeviceInfo == nil {
		return nil, fmt.Errorf("ensure: %q reported no storage devices", c.host.Name())
	}

	var out []VMFSDevice
	for _, lun := range props.StorageDeviceInfo.ScsiLun {
		disk, ok := lun.(*vimtypes.HostScsiDisk)
		if !ok {
			continue
		}
		// esx.storage.lunType disk
		if disk.LunType != string(vimtypes.ScsiLunTypeDisk) {
			continue
		}
		candidates := []string{disk.CanonicalName, disk.DisplayName, disk.DevicePath}
		out = append(out, VMFSDevice{
			CanonicalName: disk.CanonicalName,
			DevicePath:    disk.DevicePath,
			DeviceCTD:     compact(candidates),
			SizeBytes:     int64(disk.Capacity.BlockSize) * int64(disk.Capacity.Block),
		})
	}
	return out, nil
}

// DatastoreOnDevice returns the datastore already using this device, so a shared
// or reused LUN is never formatted twice.
func (c *HostVMFSCreator) DatastoreOnDevice(ctx context.Context, canonicalName string) (string, error) {
	datastores, err := c.hostDatastores(ctx)
	if err != nil {
		return "", err
	}
	for _, ds := range datastores {
		var props mo.Datastore
		if err := ds.Properties(ctx, ds.Reference(), []string{"info"}, &props); err != nil {
			// A datastore whose properties cannot be read might be the one using
			// this device: reporting it as free would format it.
			return "", fmt.Errorf("ensure: properties of a datastore on %q: %w", c.host.Name(), err)
		}
		vmfs, ok := props.Info.(*vimtypes.VmfsDatastoreInfo)
		if !ok || vmfs.Vmfs == nil {
			continue
		}
		for _, extent := range vmfs.Vmfs.Extent {
			// ESXi reports the extent as a device path on newer builds and as the
			// canonical name on older ones; either is this device.
			if extent.DiskName == canonicalName || strings.HasSuffix(extent.DiskName, canonicalName) {
				name, err := ds.ObjectName(ctx)
				if err != nil {
					return "", fmt.Errorf("ensure: name of datastore on device %q: %w", canonicalName, err)
				}
				return name, nil
			}
		}
	}
	return "", nil
}

// CreateVMFS formats the device as VMFS and creates the datastore. The device is
// the "/vmfs/devices/disks/..." path, which is the form the datastore system takes.
func (c *HostVMFSCreator) CreateVMFS(ctx context.Context, name, devicePath string) error {
	// vSphere needs a partition spec, which it derives from the device.
	options, err := c.datastore.QueryVmfsDatastoreCreateOptions(ctx, devicePath)
	if err != nil {
		return fmt.Errorf("ensure: vmfs options for %q on %q: %w", devicePath, c.host.Name(), err)
	}
	if len(options) == 0 {
		return fmt.Errorf("ensure: %q offers no VMFS create option on %q", devicePath, c.host.Name())
	}
	spec := options[0].Spec

	// The option's spec is the interface type; VMFS creation needs the concrete
	// one, which is what vSphere always returns here.
	createPtr, ok := spec.(*vimtypes.VmfsDatastoreCreateSpec)
	if !ok {
		return fmt.Errorf("ensure: %q returned a %T VMFS option, want VmfsDatastoreCreateSpec", devicePath, spec)
	}
	create := *createPtr
	create.Vmfs.VolumeName = name
	// The Ansible formatted VMFS 6 (create_datastore.yml:42).
	create.Vmfs.MajorVersion = 6
	if create.Vmfs.BlockSizeMb == 0 {
		create.Vmfs.BlockSizeMb = 1
	}

	ds, err := c.datastore.CreateVmfsDatastore(ctx, create)
	if err != nil {
		return fmt.Errorf("ensure: create vmfs datastore %q on %q: %w", name, devicePath, err)
	}
	_ = ds
	return nil
}

// hostDatastores resolves the datastores mounted on this host. v0.56 has no
// HostSystem.Datastores helper, so it reads the host's property.
func (c *HostVMFSCreator) hostDatastores(ctx context.Context) ([]*object.Datastore, error) {
	var props mo.HostSystem
	if err := c.host.Properties(ctx, c.host.Reference(), []string{"datastore"}, &props); err != nil {
		return nil, fmt.Errorf("ensure: datastores of %q: %w", c.host.Name(), err)
	}
	out := make([]*object.Datastore, 0, len(props.Datastore))
	for _, ref := range props.Datastore {
		out = append(out, object.NewDatastore(c.host.Client(), ref))
	}
	return out, nil
}

// compact drops empty and duplicate candidates, keeping the order.
func compact(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, v := range in {
		v = strings.TrimSpace(v)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}
