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

// Package vm converges the virtual machines of a nested environment: clone the
// ESXi hosts and the vCenter appliance, resize their data disks, power them on
// and wait for them to answer.
package vm

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"

	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/vim25/mo"
	vimtypes "github.com/vmware/govmomi/vim25/types"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// HardwareVersion21 is what the Ansible pins (`version: 21` in esxinested.yml).
// It is only a fallback: the clone asks the target cluster what version it would
// use by default, which is the highest its ESXi hosts support (see
// ensure.ClusterHardwareVersion).
const HardwareVersion21 = "vmx-21"

// hardwareVersion is the version to converge to: what the caller resolved, or
// the pinned fallback.
func hardwareVersion(spec CloneSpec) string {
	if strings.TrimSpace(spec.Version) != "" {
		return spec.Version
	}
	return HardwareVersion21
}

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
	// Version is the hardware version to converge to, e.g. "vmx-21". Empty means
	// HardwareVersion21. The provider resolves it from the target cluster, which
	// is the only place that knows what the hosting ESXi hosts support.
	Version string
	// NestedHV enables nested virtualisation (vvtd).
	NestedHV bool
	// Networks are the portgroups for the vmxnet3 adapters.
	Networks []string
	// DiskUnit and DiskBytes size one disk, thinly. The Ansible resizes unit 2
	// to DISKGB; zero DiskBytes leaves disks alone. If the unit does not exist on
	// the template it is added, because a nested ESXi without its data disk is
	// useless (esxinested.yml:79-92 adds unit 2 on controller 0).
	DiskUnit  int32
	DiskBytes int64
	// Owner is written to the VM's annotation so teardown can prove it owns the
	// object before destroying it (design §5.3, §13.6).
	Owner string
	// Lease is the Lease the environment was handed, written beside the owner as
	// provenance only (design §13.3).
	Lease string
	// JobNamespace is the ci-op namespace the environment belongs to, written so
	// the GC sweep can prove that namespace is gone (design §14.6).
	JobNamespace string
}

// OwnerAnnotation carries the owning environment's name on every VM we create.
const OwnerAnnotation = "nested.openshift.io/owner"

// LeaseAnnotation carries the name of the Lease the environment was handed. It
// is provenance for a human; nothing reads it.
const LeaseAnnotation = "nested.openshift.io/lease"

// JobNamespaceAnnotation carries the ci-op namespace the environment belongs to.
// The sweep needs it: the environment's own name is not a statement about the job
// that created it, so the namespace recorded here is the second gate (§14.6).
const JobNamespaceAnnotation = "nested.openshift.io/job-namespace"

// annotations renders the ownership annotations as the VM's annotation: one
// "key=value" line each, which is the form ownershipOf and the sweep read back.
// An empty value is left out rather than written blank, so "not set" and "set to
// empty" stay the same thing.
func annotations(owner, lease, jobNamespace string) string {
	lines := make([]string, 0, 3)
	if owner != "" {
		lines = append(lines, OwnerAnnotation+"="+owner)
	}
	if lease != "" {
		lines = append(lines, LeaseAnnotation+"="+lease)
	}
	if jobNamespace != "" {
		lines = append(lines, JobNamespaceAnnotation+"="+jobNamespace)
	}
	return strings.Join(lines, "\n")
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
		if err := adoptExisting(ctx, existing, spec.Owner, spec.Lease, spec.JobNamespace); err != nil {
			return nil, false, err
		}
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
		// Two reconciles can race on the same name (a retried job). The loser
		// re-reads and adopts, which is the same rule as the check above.
		if existing, lookupErr := f.VirtualMachine(ctx, spec.Name); lookupErr == nil {
			adoptErr := adoptExisting(ctx, existing, spec.Owner, spec.Lease, spec.JobNamespace)
			if adoptErr == nil {
				return existing, false, nil
			}
			return nil, false, adoptErr
		}
		return nil, false, fmt.Errorf("vm: clone %q: %w", spec.Name, err)
	}
	if err := task.Wait(ctx); err != nil {
		return nil, false, fmt.Errorf("vm: wait for clone of %q: %w", spec.Name, err)
	}

	created, err := f.VirtualMachine(ctx, spec.Name)
	if err != nil {
		return nil, false, fmt.Errorf("vm: find %q after clone: %w", spec.Name, err)
	}

	// The clone does not reliably carry the annotation (vcsim drops it, and an
	// older vCenter can too), and teardown depends on it, so set it explicitly.
	if err := adoptExisting(ctx, created, spec.Owner, spec.Lease, spec.JobNamespace); err != nil {
		return nil, false, err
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

	pool, err := resourcePool(ctx, f, spec)
	if err != nil {
		return vimtypes.VirtualMachineCloneSpec{}, err
	}
	poolRef := pool.Reference()
	location.Pool = &poolRef
	if ds := strings.TrimSpace(spec.Datastore); ds != "" {
		datastore, err := f.Datastore(ctx, ds)
		if err != nil {
			return vimtypes.VirtualMachineCloneSpec{}, fmt.Errorf("vm: datastore %q: %w", ds, err)
		}
		ref := datastore.Reference()
		location.Datastore = &ref
	}

	config := configSpec(spec)
	config.Annotation = annotations(spec.Owner, spec.Lease, spec.JobNamespace)
	if nics, err := nicChanges(ctx, f, spec); err != nil {
		return vimtypes.VirtualMachineCloneSpec{}, err
	} else {
		config.DeviceChange = append(config.DeviceChange, nics...)
	}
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
		CpuAllocation:     &vimtypes.ResourceAllocationInfo{Shares: &high},
		MemoryAllocation:  &vimtypes.ResourceAllocationInfo{Shares: &high},
	}
	if spec.NestedHV {
		// nestedHVEnabled is the supported field for nested virtualisation, on the
		// spec and on the config. The Ansible's vhv.enable extraConfig is not: the
		// hypervisor accepts it, folds it into this flag and drops the entry, so
		// comparing the entry reconfigures the VM on every pass forever.
		enabled := true
		config.NestedHVEnabled = &enabled
		// vvtd is a separate capability (virtualised VT-d), and it does persist as
		// extraConfig.
		config.ExtraConfig = append(config.ExtraConfig,
			&vimtypes.OptionValue{Key: "vvtd.enabled", Value: "TRUE"})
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

// Ownership is what a VM says about itself: which environment created it, which
// Lease that environment was handed, and which job namespace it belongs to.
type Ownership struct {
	Owner        string
	Lease        string
	JobNamespace string
}

// ownershipOf reads every ownership annotation off a VM in one round trip.
func ownershipOf(ctx context.Context, vmObj *object.VirtualMachine) (Ownership, error) {
	var props mo.VirtualMachine
	if err := vmObj.Properties(ctx, vmObj.Reference(), []string{"config.annotation"}, &props); err != nil {
		return Ownership{}, fmt.Errorf("vm: read annotation of %q: %w", vmObj.Name(), err)
	}
	var got Ownership
	if props.Config == nil {
		return got, nil
	}
	for _, line := range strings.Split(props.Config.Annotation, "\n") {
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(line, OwnerAnnotation+"="); ok {
			got.Owner = strings.TrimSpace(v)
		}
		if v, ok := strings.CutPrefix(line, LeaseAnnotation+"="); ok {
			got.Lease = strings.TrimSpace(v)
		}
		if v, ok := strings.CutPrefix(line, JobNamespaceAnnotation+"="); ok {
			got.JobNamespace = strings.TrimSpace(v)
		}
	}
	return got, nil
}

// OwnerOf exposes the owner annotation for teardown decisions.
func OwnerOf(ctx context.Context, vmObj *object.VirtualMachine) (string, error) {
	got, err := ownershipOf(ctx, vmObj)
	return got.Owner, err
}

// OwnershipOf exposes every annotation, for the GC sweep: it needs the job
// namespace the VMs record, not only which environment claimed them.
func OwnershipOf(ctx context.Context, vmObj *object.VirtualMachine) (Ownership, error) {
	return ownershipOf(ctx, vmObj)
}

// adoptExisting converges the ownership annotations on a VM a deploy found
// under its own name. A VM carrying a foreign owner annotation is a collision,
// not an adoption: two environments must never share a VM name (design §5.3).
// A VM with no owner annotation, or a partial set, is the crash window between
// the clone or import and its annotation reconfigure: the retry finishes it
// rather than leaving a VM no reconcile can adopt and no teardown can delete.
func adoptExisting(ctx context.Context, vmObj *object.VirtualMachine, owner, lease, jobNamespace string) error {
	if owner == "" {
		return nil
	}
	got, err := ownershipOf(ctx, vmObj)
	if err != nil {
		return err
	}
	if got.Owner != "" && got.Owner != owner {
		return fmt.Errorf("vm: %q exists and is owned by %q, not %q", vmObj.Name(), got.Owner, owner)
	}
	if got.Owner == owner && got.Lease == lease && got.JobNamespace == jobNamespace {
		return nil
	}
	task, err := vmObj.Reconfigure(ctx, vimtypes.VirtualMachineConfigSpec{
		Annotation: annotations(owner, lease, jobNamespace),
	})
	if err != nil {
		return fmt.Errorf("vm: set owner annotation on %q: %w", vmObj.Name(), err)
	}
	if err := task.Wait(ctx); err != nil {
		return fmt.Errorf("vm: wait for owner annotation on %q: %w", vmObj.Name(), err)
	}
	return nil
}

// RequireOwner refuses a VM whose owner annotation is not this environment.
// Teardown needs it because the VM name is caller-supplied: a name match is not
// proof we created the VM, and an unannotated one may belong to another job.
func RequireOwner(name, owner, environment string) error {
	if owner != environment {
		return fmt.Errorf("refusing to delete %q: owned by %q, not %q", name, owner, environment)
	}
	return nil
}

// nicChanges attaches one connected vmxnet3 per network, which is what the
// Ansible does after cloning because vmware_guest cannot enable them
// (esxinested.yml:56-77).
func nicChanges(ctx context.Context, f *find.Finder, spec CloneSpec) ([]vimtypes.BaseVirtualDeviceConfigSpec, error) {
	if len(spec.Networks) == 0 {
		return nil, nil
	}
	var out []vimtypes.BaseVirtualDeviceConfigSpec
	for i, network := range spec.Networks {
		if strings.TrimSpace(network) == "" {
			continue
		}
		ref, err := f.Network(ctx, network)
		if err != nil {
			return nil, fmt.Errorf("vm: network %q: %w", network, err)
		}
		backing, err := ref.EthernetCardBackingInfo(ctx)
		if err != nil {
			return nil, fmt.Errorf("vm: backing for network %q: %w", network, err)
		}
		card := &vimtypes.VirtualVmxnet3{}
		card.Key = int32(-100 - i) // negative keys allocate new devices
		card.DeviceInfo = &vimtypes.Description{Label: fmt.Sprintf("Network adapter %d", i+1)}
		card.Backing = backing
		connected := true
		card.Connectable = &vimtypes.VirtualDeviceConnectInfo{Connected: connected, StartConnected: connected}
		out = append(out, &vimtypes.VirtualDeviceConfigSpec{
			Operation: vimtypes.VirtualDeviceConfigSpecOperationAdd,
			Device:    card,
		})
	}
	return out, nil
}

// EnsureDisk converges the disk at unit: it resizes an existing disk, and adds
// one on a paravirtual controller when the template has none there. Silently
// skipping a missing data disk would leave a nested ESXi with no storage.
func EnsureDisk(ctx context.Context, vmObj *object.VirtualMachine, unit int32, sizeBytes int64) error {
	if sizeBytes <= 0 {
		return nil
	}
	devices, err := vmObj.Device(ctx)
	if err != nil {
		return fmt.Errorf("vm: devices of %q: %w", vmObj.Name(), err)
	}
	if err := ResizeDisk(ctx, vmObj, unit, sizeBytes); err == nil {
		return nil
	} else if !errors.Is(err, errNoDiskAtUnit) {
		// Only a missing disk means "add one". Any other resize failure would
		// otherwise be retried as an add at an occupied unit, and the real error
		// would be replaced by a misleading one on every reconcile.
		return err
	}

	// The disk goes on the VM's own datastore, read from its property rather than
	// guessed, so it lands beside the VM.
	var props mo.VirtualMachine
	if err := vmObj.Properties(ctx, vmObj.Reference(), []string{"datastore"}, &props); err != nil {
		return fmt.Errorf("vm: datastore of %q: %w", vmObj.Name(), err)
	}
	if len(props.Datastore) == 0 {
		return fmt.Errorf("vm: %q has no datastore to put disk %d on", vmObj.Name(), unit)
	}
	datastoreRef := props.Datastore[0]

	controller := devices.PickController((*vimtypes.VirtualSCSIController)(nil))
	var disk *vimtypes.VirtualDisk
	if controller != nil {
		disk = devices.CreateDisk(controller, datastoreRef, "")
	} else {
		// No paravirtual controller on the template: add the controller and the
		// disk that hangs off it.
		scsi := &vimtypes.ParaVirtualSCSIController{
			VirtualSCSIController: vimtypes.VirtualSCSIController{
				VirtualController: vimtypes.VirtualController{
					VirtualDevice: vimtypes.VirtualDevice{
						Key:           int32(-200),
						DeviceInfo:    &vimtypes.Description{Label: "SCSI controller 0"},
						ControllerKey: 100,
					},
					BusNumber: 0,
				},
			},
		}
		addController := &vimtypes.VirtualDeviceConfigSpec{
			Operation: vimtypes.VirtualDeviceConfigSpecOperationAdd,
			Device:    scsi,
		}
		if err := vmObj.AddDevice(ctx, addController.Device); err != nil {
			return fmt.Errorf("vm: add scsi controller to %q: %w", vmObj.Name(), err)
		}
		devices, err = vmObj.Device(ctx)
		if err != nil {
			return fmt.Errorf("vm: devices of %q: %w", vmObj.Name(), err)
		}
		controller = devices.PickController((*vimtypes.VirtualSCSIController)(nil))
		if controller == nil {
			return fmt.Errorf("vm: no scsi controller on %q after adding one", vmObj.Name())
		}
		disk = devices.CreateDisk(controller, datastoreRef, "")
	}
	unitNumber := unit
	disk.UnitNumber = &unitNumber
	disk.CapacityInBytes = sizeBytes
	disk.CapacityInKB = sizeBytes / 1024
	if backing, ok := disk.Backing.(*vimtypes.VirtualDiskFlatVer2BackingInfo); ok {
		backing.ThinProvisioned = vimtypes.NewBool(true)
		disk.Backing = backing
	}
	if err := vmObj.AddDevice(ctx, disk); err != nil {
		return fmt.Errorf("vm: add disk %d to %q: %w", unit, vmObj.Name(), err)
	}
	return nil
}

// editDevice edits one existing device. It does not use govmomi's EditDevice,
// which also sends FileOperationReplace: vSphere rejects a capacity change paired
// with a file replacement ("Invalid operation for device '0'"), so growing a disk
// has to carry the operation alone.
func editDevice(ctx context.Context, vmObj *object.VirtualMachine, device vimtypes.BaseVirtualDevice) error {
	task, err := vmObj.Reconfigure(ctx, editSpec(device))
	if err != nil {
		return err
	}
	return task.Wait(ctx)
}

// editSpec is the reconfigure body for an edit: the operation and nothing else.
func editSpec(device vimtypes.BaseVirtualDevice) vimtypes.VirtualMachineConfigSpec {
	return vimtypes.VirtualMachineConfigSpec{
		DeviceChange: []vimtypes.BaseVirtualDeviceConfigSpec{
			&vimtypes.VirtualDeviceConfigSpec{
				Operation: vimtypes.VirtualDeviceConfigSpecOperationEdit,
				Device:    device,
			},
		},
	}
}

// ApplyHardware converges the hardware the Ansible pinned: CPU count, cores per
// socket, memory, high shares, hardware version and nested virtualisation. It runs
// after a clone or an OVF deploy, because neither reliably carries all of it: an
// OVF's own spec wins at deploy time, and older vCenters drop parts of a clone spec.
//
// It reads before it writes. A converged host used to get a Reconfigure task on
// every pass — a vSphere edit of a powered-on VM, every pollInterval, for every
// host, changing nothing.
func ApplyHardware(ctx context.Context, vmObj *object.VirtualMachine, spec CloneSpec) error {
	var props mo.VirtualMachine
	if err := vmObj.Properties(ctx, vmObj.Reference(), hardwareProps, &props); err != nil {
		return fmt.Errorf("vm: read hardware of %q: %w", vmObj.Name(), err)
	}
	// A hardware version is a power-cycle operation: vSphere accepts the task on a
	// powered-on VM and leaves the version where it was, so asking for it here
	// leaks a difference that no pass can ever close — the reconfigure would run
	// forever. The version is pinned at deploy time (the OVF or the template),
	// and upgraded only when the VM is already off.
	poweredOff := props.Runtime.PowerState == vimtypes.VirtualMachinePowerStatePoweredOff
	if differences := hardwareDifferences(props, spec, poweredOff); len(differences) == 0 {
		return nil
	} else {
		// Named, so a pass that keeps reconfiguring says why instead of looking
		// like the same blind write it used to be.
		logf.FromContext(ctx).V(1).Info("reconfiguring host hardware",
			"vm", vmObj.Name(), "differences", differences, "poweredOff", poweredOff)
	}
	config := configSpec(spec)
	if !poweredOff {
		config.Version = ""
	}
	task, err := vmObj.Reconfigure(ctx, *config)
	if err != nil {
		return fmt.Errorf("vm: reconfigure %q: %w", vmObj.Name(), err)
	}
	if err := task.Wait(ctx); err != nil {
		return fmt.Errorf("vm: wait for reconfigure of %q: %w", vmObj.Name(), err)
	}
	if poweredOff && props.Config.Version != hardwareVersion(spec) {
		// Not a Reconfigure field: vCenter accepts config.version in the spec, runs
		// the task to success and leaves the version where it was (seen twice live,
		// on vCenter 9). UpgradeVM is the API for it, and it needs the VM powered
		// off — a nested ESXi is never powered off for us, so this only helps a
		// fresh host between its deploy and its power-on.
		if err := UpgradeHardwareVersion(ctx, vmObj, hardwareVersion(spec)); err != nil {
			return err
		}
	}
	return nil
}

// UpgradeHardwareVersion moves a powered-off VM to version, e.g. "vmx-22".
func UpgradeHardwareVersion(ctx context.Context, vmObj *object.VirtualMachine, version string) error {
	task, err := vmObj.UpgradeVM(ctx, version)
	if err != nil {
		return fmt.Errorf("vm: upgrade hardware of %q to %s: %w", vmObj.Name(), version, err)
	}
	if err := task.Wait(ctx); err != nil {
		return fmt.Errorf("vm: wait for hardware upgrade of %q: %w", vmObj.Name(), err)
	}
	return nil
}

// hardwareProps is exactly what configSpec writes, so the read costs no more than
// the decision needs, plus the power state that decides whether the version is
// even askable.
var hardwareProps = []string{
	"config.hardware.numCPU",
	"config.hardware.numCoresPerSocket",
	"config.hardware.memoryMB",
	"config.version",
	"config.cpuAllocation",
	"config.memoryAllocation",
	"config.extraConfig",
	"config.nestedHVEnabled",
	"runtime.powerState",
}

// hardwareDifferences names what configSpec would still change. A field that
// cannot be read counts as a difference: reconfiguring a converged VM is cheap,
// skipping a needed change is not. The version is compared only when the VM is
// off, for the reason in ApplyHardware.
func hardwareDifferences(props mo.VirtualMachine, spec CloneSpec, poweredOff bool) []string {
	if props.Config == nil {
		return []string{"config"} // nothing readable, so nothing is known to match
	}
	var out []string
	if hw := props.Config.Hardware; hw.NumCPU != spec.CPUs || int64(hw.MemoryMB) != spec.MemoryMiB {
		out = append(out, "cpu/memory")
	}
	if hw := props.Config.Hardware; hw.NumCoresPerSocket == nil || *hw.NumCoresPerSocket != spec.CoresPerSocket {
		out = append(out, "coresPerSocket")
	}
	if poweredOff && props.Config.Version != hardwareVersion(spec) {
		out = append(out, "version "+props.Config.Version+" -> "+hardwareVersion(spec))
	}
	if props.Config.CpuAllocation == nil || props.Config.CpuAllocation.Shares == nil ||
		props.Config.CpuAllocation.Shares.Level != vimtypes.SharesLevelHigh {
		out = append(out, "cpu shares")
	}
	if props.Config.MemoryAllocation == nil || props.Config.MemoryAllocation.Shares == nil ||
		props.Config.MemoryAllocation.Shares.Level != vimtypes.SharesLevelHigh {
		out = append(out, "memory shares")
	}
	if spec.NestedHV {
		if props.Config.NestedHVEnabled == nil || !*props.Config.NestedHVEnabled {
			out = append(out, "nestedHV")
		}
		// vvtd is read back as extraConfig, unlike nestedHV.
		if !extraConfigTrue(props.Config.ExtraConfig, "vvtd.enabled") {
			out = append(out, "extraConfig vvtd.enabled")
		}
	}
	return out
}

// extraConfigTrue reports whether an extraConfig key is set to TRUE. vSphere
// stores these as strings, but the type is interface{}, so compare the rendered
// value rather than asserting one.
func extraConfigTrue(options []vimtypes.BaseOptionValue, key string) bool {
	for _, option := range options {
		value, ok := option.(*vimtypes.OptionValue)
		if !ok || value.Key != key {
			continue
		}
		return strings.EqualFold(fmt.Sprint(value.Value), "TRUE")
	}
	return false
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
		if disk.CapacityInBytes >= sizeBytes {
			return nil // vSphere cannot shrink; leave the bigger disk alone
		}
		disk.CapacityInBytes = sizeBytes
		disk.CapacityInKB = sizeBytes / 1024
		if b, ok := disk.Backing.(*vimtypes.VirtualDiskFlatVer2BackingInfo); ok {
			b.ThinProvisioned = vimtypes.NewBool(true)
			disk.Backing = b
		}
		if err := editDevice(ctx, vm, disk); err != nil {
			return fmt.Errorf("vm: resize disk %d of %q: %w", unit, vm.Name(), err)
		}
		return nil
	}
	return fmt.Errorf("vm: %q has no disk at unit %d: %w", vm.Name(), unit, errNoDiskAtUnit)
}

// errNoDiskAtUnit means the VM simply has no disk at that unit, which is the one
// resize outcome that asks for a disk to be added instead.
var errNoDiskAtUnit = errors.New("no disk at unit")

// GuestAddress returns the VM's IPv4 address, and requires guest tools to be
// running: an address without tools means the guest is not yet usable by the
// next phase, which is the difference between the Ansible's `wait_for_ip` and
// `wait_for_tools` (esxinested.yml:100-109).
func GuestAddress(ctx context.Context, vmObj *object.VirtualMachine) (string, error) {
	var props mo.VirtualMachine
	if err := vmObj.Properties(ctx, vmObj.Reference(), []string{"guest"}, &props); err != nil {
		return "", fmt.Errorf("vm: guest state of %q: %w", vmObj.Name(), err)
	}
	if props.Guest == nil || props.Guest.IpAddress == "" {
		return "", fmt.Errorf("vm: %q has no guest address yet", vmObj.Name())
	}
	if props.Guest.ToolsRunningStatus != string(vimtypes.VirtualMachineToolsRunningStatusGuestToolsRunning) {
		return "", fmt.Errorf("vm: %q guest tools are %q", vmObj.Name(), props.Guest.ToolsRunningStatus)
	}
	ip := net.ParseIP(props.Guest.IpAddress)
	if ip.To4() == nil {
		return "", fmt.Errorf("vm: %q has a non-IPv4 address %q", vmObj.Name(), props.Guest.IpAddress)
	}
	// A 169.254.x.x address is the guest's own link-local fallback, which is what
	// an ESXi appliance shows when DHCP gave it nothing. Reporting it as the host's
	// address turns "no lease" into "host not found" two phases later.
	if ip.IsLinkLocalUnicast() {
		return "", fmt.Errorf("vm: %q only has the link-local address %q, so it has no DHCP lease", vmObj.Name(), props.Guest.IpAddress)
	}
	return props.Guest.IpAddress, nil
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

// SetVAppProperties sets vApp property values by their Id.
//
// This is the route for values an appliance marks as not user configurable: the
// OVF property mapping cannot carry them (vSphere rejects the import with
// "Property X is not user configurable"), but the API can edit them on the
// deployed VM, and the appliance reads them at first boot. nested-ova-ansible sets
// them the same way (vcnested.yml:72-98).
func SetVAppProperties(ctx context.Context, vmObj *object.VirtualMachine, props map[string]string) error {
	if len(props) == 0 {
		return nil
	}
	var vmProps mo.VirtualMachine
	if err := vmObj.Properties(ctx, vmObj.Reference(), []string{"config.vAppConfig"}, &vmProps); err != nil {
		return fmt.Errorf("vm: vApp config of %q: %w", vmObj.Name(), err)
	}
	if vmProps.Config == nil || vmProps.Config.VAppConfig == nil {
		return fmt.Errorf("vm: %q has no vApp config, so its properties cannot be set", vmObj.Name())
	}
	info := vmProps.Config.VAppConfig.GetVmConfigInfo()
	if info == nil {
		return fmt.Errorf("vm: %q has no vApp config, so its properties cannot be set", vmObj.Name())
	}
	byID := make(map[string]vimtypes.VAppPropertyInfo, len(info.Property))
	for _, p := range info.Property {
		byID[p.Id] = p
	}

	keys := make([]string, 0, len(props))
	for k := range props {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	updates := make([]vimtypes.VAppPropertySpec, 0, len(keys))
	for _, id := range keys {
		current, ok := byID[id]
		if !ok {
			// An appliance version that dropped one property must not fail the
			// deploy, but a name the appliance knows none of means the caller is
			// wrong, and carrying on would leave a silently unconfigured appliance.
			continue
		}
		current.Value = props[id]
		// The reference Ansible sets this on exactly the properties the appliance
		// declares as not user configurable (vcnested.yml:79-90), which is the
		// payload known to be accepted for them.
		current.UserConfigurable = vimtypes.NewBool(true)
		updates = append(updates, vimtypes.VAppPropertySpec{
			ArrayUpdateSpec: vimtypes.ArrayUpdateSpec{Operation: vimtypes.ArrayUpdateOperationEdit},
			Info:            &current,
		})
	}

	if len(updates) == 0 {
		return fmt.Errorf("vm: %q declares none of the requested vApp properties (%s)", vmObj.Name(), strings.Join(keys, ", "))
	}
	task, err := vmObj.Reconfigure(ctx, vimtypes.VirtualMachineConfigSpec{
		VAppConfig: &vimtypes.VmConfigSpec{Property: updates},
	})
	if err != nil {
		return fmt.Errorf("vm: set vApp properties on %q: %w", vmObj.Name(), err)
	}
	if err := task.Wait(ctx); err != nil {
		return fmt.Errorf("vm: wait for vApp properties on %q: %w", vmObj.Name(), err)
	}
	return nil
}

// Destroy powers the VM off when it is on, then destroys it.
//
// vCenter refuses to destroy a powered-on VM ("the attempted operation cannot be
// performed in the current state"), which is how a teardown blocks and leaves the
// environment's VMs behind for the next run to adopt.
func Destroy(ctx context.Context, vmObj *object.VirtualMachine) error {
	state, err := State(ctx, vmObj)
	if err != nil {
		return err
	}
	if state != vimtypes.VirtualMachinePowerStatePoweredOff {
		task, err := vmObj.PowerOff(ctx)
		if err != nil {
			return fmt.Errorf("vm: power off %q: %w", vmObj.Name(), err)
		}
		if err := task.Wait(ctx); err != nil {
			return fmt.Errorf("vm: wait for power off of %q: %w", vmObj.Name(), err)
		}
	}
	task, err := vmObj.Destroy(ctx)
	if err != nil {
		return fmt.Errorf("vm: destroy %q: %w", vmObj.Name(), err)
	}
	return task.Wait(ctx)
}
