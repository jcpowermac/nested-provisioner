// Package vm converges the virtual machines of a nested environment: clone the
// ESXi hosts and the vCenter appliance, resize their data disks, power them on
// and wait for them to answer.
package vm

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/object"
	vimtypes "github.com/vmware/govmomi/vim25/types"
)

// HardwareVersion21 is what the Ansible pins (`version: 21` in esxinested.yml);
// nested ESXi will not run on an older virtual hardware version.
const HardwareVersion21 = "vmx-21"

// CloneSpec is everything needed to converge one nested VM.
type CloneSpec struct {
	// Name is the VM name; it is also the idempotency key.
	Name string
	// TemplatePath is the inventory name or path of the source VM.
	TemplatePath string
	// Datacenter and Cluster place the clone.
	Datacenter string
	Cluster    string
	// Folder is the VM folder relative to the datacenter, e.g. "vm/nested".
	Folder string
	// Datastore is optional; empty keeps the template's datastore.
	Datastore string
	// CPUs and CoresPerSocket mirror the Ansible's num_cpus and
	// num_cpu_cores_per_socket, which it sets to the same value.
	CPUs           int32
	CoresPerSocket int32
	// MemoryMiB is the guest memory.
	MemoryMiB int64
	// NestedHV enables nested virtualisation (vvtd).
	NestedHV bool
	// Networks are the portgroups for the vmxnet3 adapters.
	Networks []string
	// DiskUnit and DiskBytes size one disk, thinly. The Ansible resizes unit 2
	// to DISKGB; zero DiskBytes leaves disks alone.
	DiskUnit  int32
	DiskBytes int64
}

// DiskInfo is one disk of a VM.
type DiskInfo struct {
	UnitNumber    int32
	CapacityBytes int64
}

// CloneFromTemplate converges a VM by name. Returns created=true only when this
// call cloned it; an existing VM is left alone, which is what makes a retried
// reconcile safe.
func CloneFromTemplate(ctx context.Context, f *find.Finder, spec CloneSpec) (*object.VirtualMachine, bool, error) {
	if strings.TrimSpace(spec.Name) == "" {
		return nil, false, fmt.Errorf("vm: name is required")
	}
	if strings.TrimSpace(spec.TemplatePath) == "" {
		return nil, false, fmt.Errorf("vm: templatePath is required for %q", spec.Name)
	}

	if existing, err := f.VirtualMachine(ctx, spec.Name); err == nil {
		return existing, false, nil
	} else if !isNotFound(err) {
		return nil, false, fmt.Errorf("vm: look up %q: %w", spec.Name, err)
	}

	template, err := f.VirtualMachine(ctx, spec.TemplatePath)
	if err != nil {
		return nil, false, fmt.Errorf("vm: template %q: %w", spec.TemplatePath, err)
	}

	folder, err := f.Folder(ctx, spec.Folder)
	if err != nil {
		return nil, false, fmt.Errorf("vm: folder %q: %w", spec.Folder, err)
	}

	cloneSpec, err := buildCloneSpec(ctx, f, spec)
	if err != nil {
		return nil, false, err
	}

	task, err := template.Clone(ctx, folder, spec.Name, cloneSpec)
	if err != nil {
		return nil, false, fmt.Errorf("vm: clone %q: %w", spec.Name, err)
	}
	if err := task.Wait(ctx); err != nil {
		return nil, false, fmt.Errorf("vm: wait for clone of %q: %w", spec.Name, err)
	}

	created, err := f.VirtualMachine(ctx, spec.Name)
	if err != nil {
		return nil, false, fmt.Errorf("vm: find %q after clone: %w", spec.Name, err)
	}
	return created, true, nil
}

func resourcePool(ctx context.Context, f *find.Finder, spec CloneSpec) (*object.ResourcePool, error) {
	if spec.Cluster != "" {
		cluster, err := f.ClusterComputeResource(ctx, spec.Cluster)
		if err != nil {
			return nil, fmt.Errorf("vm: cluster %q: %w", spec.Cluster, err)
		}
		pool, err := cluster.ResourcePool(ctx)
		if err != nil {
			return nil, fmt.Errorf("vm: resource pool of cluster %q: %w", spec.Cluster, err)
		}
		return pool, nil
	}
	pool, err := f.DefaultResourcePool(ctx)
	if err != nil {
		return nil, fmt.Errorf("vm: resource pool for %q: %w", spec.Name, err)
	}
	return pool, nil
}

func buildCloneSpec(ctx context.Context, f *find.Finder, spec CloneSpec) (vimtypes.VirtualMachineCloneSpec, error) {
	location := vimtypes.VirtualMachineRelocateSpec{}

	folderRef := folderRefOf(ctx, f, spec.Folder)
	if folderRef == nil {
		return vimtypes.VirtualMachineCloneSpec{}, fmt.Errorf("vm: folder %q not found", spec.Folder)
	}
	location.Folder = folderRef

	if pool, err := resourcePool(ctx, f, spec); err == nil {
		ref := pool.Reference()
		location.Pool = &ref
	}
	if ds := strings.TrimSpace(spec.Datastore); ds != "" {
		datastore, err := f.Datastore(ctx, ds)
		if err != nil {
			return vimtypes.VirtualMachineCloneSpec{}, fmt.Errorf("vm: datastore %q: %w", ds, err)
		}
		ref := datastore.Reference()
		location.Datastore = &ref
	}

	config := configSpec(spec)
	if spec.DiskBytes > 0 {
		deviceChange, err := diskResizeChange(ctx, f, spec)
		if err != nil {
			return vimtypes.VirtualMachineCloneSpec{}, err
		}
		if deviceChange != nil {
			config.DeviceChange = append(config.DeviceChange, deviceChange)
		}
	}

	return vimtypes.VirtualMachineCloneSpec{
		Location: location,
		Config:   config,
		PowerOn:  false,
		Template: false,
	}, nil
}

// configSpec is the hardware half of the clone: what the Ansible sets as
// `hardware:` in esxinested.yml. It is separate from the clone so its intent can
// be asserted without a simulator that models every field.
func configSpec(spec CloneSpec) *vimtypes.VirtualMachineConfigSpec {
	high := vimtypes.SharesInfo{Level: vimtypes.SharesLevelHigh}
	cores := spec.CoresPerSocket
	config := &vimtypes.VirtualMachineConfigSpec{
		NumCPUs:           spec.CPUs,
		NumCoresPerSocket: &cores,
		MemoryMB:          spec.MemoryMiB,
		Version:           HardwareVersion21,
		CpuAllocation:     &vimtypes.ResourceAllocationInfo{Shares: &high},
		MemoryAllocation:  &vimtypes.ResourceAllocationInfo{Shares: &high},
	}
	if spec.NestedHV {
		// govmomi v0.56 dropped VirtualMachineFlagInfo.NestedHVEnabled (the
		// Ansible's nested_virt), so nested virtualisation is requested the way
		// the hypervisor reads it: the vvtd/vhv extraConfig pair.
		config.ExtraConfig = append(config.ExtraConfig,
			&vimtypes.OptionValue{Key: "vvtd.enabled", Value: "TRUE"},
			&vimtypes.OptionValue{Key: "vhv.enable", Value: "TRUE"})
	}
	return config
}

// diskResizeChange builds the device change for the data disk. The unit may not
// exist on the template yet (the Ansible adds unit 2), in which case resize
// happens after the clone via ResizeDisk.
func diskResizeChange(ctx context.Context, f *find.Finder, spec CloneSpec) (*vimtypes.VirtualDeviceConfigSpec, error) {
	template, err := f.VirtualMachine(ctx, spec.TemplatePath)
	if err != nil {
		return nil, fmt.Errorf("vm: template %q: %w", spec.TemplatePath, err)
	}
	devices, err := template.Device(ctx)
	if err != nil {
		return nil, fmt.Errorf("vm: devices of template: %w", err)
	}
	for _, d := range devices.SelectByType((*vimtypes.VirtualDisk)(nil)) {
		disk, ok := d.(*vimtypes.VirtualDisk)
		if !ok || disk.UnitNumber == nil || *disk.UnitNumber != spec.DiskUnit {
			continue
		}
		disk.CapacityInBytes = spec.DiskBytes
		disk.CapacityInKB = spec.DiskBytes / 1024
		return &vimtypes.VirtualDeviceConfigSpec{
			Operation: vimtypes.VirtualDeviceConfigSpecOperationEdit,
			Device:    disk,
		}, nil
	}
	return nil, nil
}

// Disks returns a VM's disks.
func Disks(ctx context.Context, vm *object.VirtualMachine) ([]DiskInfo, error) {
	devices, err := vm.Device(ctx)
	if err != nil {
		return nil, fmt.Errorf("vm: devices of %q: %w", vm.Name(), err)
	}
	var out []DiskInfo
	for _, d := range devices.SelectByType((*vimtypes.VirtualDisk)(nil)) {
		disk, ok := d.(*vimtypes.VirtualDisk)
		if !ok {
			continue
		}
		var unit int32
		if disk.UnitNumber != nil {
			unit = *disk.UnitNumber
		}
		out = append(out, DiskInfo{UnitNumber: unit, CapacityBytes: disk.CapacityInBytes})
	}
	return out, nil
}

// ResizeDisk grows (or sets) the disk at unit to sizeBytes, thinly. It is
// separate from the clone because the data disk may not exist on the template.
func ResizeDisk(ctx context.Context, vm *object.VirtualMachine, unit int32, sizeBytes int64) error {
	devices, err := vm.Device(ctx)
	if err != nil {
		return fmt.Errorf("vm: devices of %q: %w", vm.Name(), err)
	}
	for _, d := range devices.SelectByType((*vimtypes.VirtualDisk)(nil)) {
		disk, ok := d.(*vimtypes.VirtualDisk)
		if !ok || disk.UnitNumber == nil || *disk.UnitNumber != unit {
			continue
		}
		disk.CapacityInBytes = sizeBytes
		disk.CapacityInKB = sizeBytes / 1024
		if b, ok := disk.Backing.(*vimtypes.VirtualDiskFlatVer2BackingInfo); ok {
			b.ThinProvisioned = vimtypes.NewBool(true)
			disk.Backing = b
		}
		// EditDevice is synchronous in govmomi v0.56: it waits for the task.
		if err := vm.EditDevice(ctx, disk); err != nil {
			return fmt.Errorf("vm: resize disk %d of %q: %w", unit, vm.Name(), err)
		}
		return nil
	}
	return fmt.Errorf("vm: %q has no disk at unit %d", vm.Name(), unit)
}

// State reports the VM's power state.
func State(ctx context.Context, vm *object.VirtualMachine) (vimtypes.VirtualMachinePowerState, error) {
	powered, err := vm.PowerState(ctx)
	if err != nil {
		return "", fmt.Errorf("vm: power state of %q: %w", vm.Name(), err)
	}
	return powered, nil
}

// PowerOn powers the VM on, treating an already-powered-on VM as success so a
// retried reconcile does not fail.
func PowerOn(ctx context.Context, vm *object.VirtualMachine) error {
	state, err := State(ctx, vm)
	if err != nil {
		return err
	}
	if state == vimtypes.VirtualMachinePowerStatePoweredOn {
		return nil
	}
	task, err := vm.PowerOn(ctx)
	if err != nil {
		return fmt.Errorf("vm: power on %q: %w", vm.Name(), err)
	}
	if err := task.Wait(ctx); err != nil {
		return fmt.Errorf("vm: wait for power on of %q: %w", vm.Name(), err)
	}
	return nil
}

// folderRefOf resolves a folder to its reference, or nil when missing.
func folderRefOf(ctx context.Context, f *find.Finder, path string) *vimtypes.ManagedObjectReference {
	folder, err := f.Folder(ctx, path)
	if err != nil {
		return nil
	}
	ref := folder.Reference()
	return &ref
}

func isNotFound(err error) bool {
	var notFound *find.NotFoundError
	var defNotFound *find.DefaultNotFoundError
	return errors.As(err, &notFound) || errors.As(err, &defNotFound)
}
