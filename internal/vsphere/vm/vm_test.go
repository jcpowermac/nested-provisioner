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

package vm

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/vmware/govmomi"
	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25/mo"
	vimtypes "github.com/vmware/govmomi/vim25/types"
)

// startVCSim brings up a model with one existing VM to clone from.
func startVCSim(t *testing.T) (*object.Datacenter, *find.Finder, []*object.VirtualMachine) {
	t.Helper()
	m := simulator.VPX()
	m.Datacenter = 1
	m.Cluster = 1
	m.Host = 2
	m.Machine = 1 // one VM we can use as the template
	if err := m.Create(); err != nil {
		t.Fatalf("vcsim model: %v", err)
	}
	srv := m.Service.NewServer()
	t.Cleanup(srv.Close)

	c, err := govmomi.NewClient(context.Background(), srv.URL, true)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	f := find.NewFinder(c.Client, false)
	dc, err := f.Datacenter(context.Background(), "DC0")
	if err != nil {
		t.Fatalf("datacenter: %v", err)
	}
	f.SetDatacenter(dc)
	// The vms phase ensures this folder before cloning; here the test does it.
	folders, err := dc.Folders(context.Background())
	if err != nil {
		t.Fatalf("folders: %v", err)
	}
	if _, err := folders.VmFolder.CreateFolder(context.Background(), "nested"); err != nil {
		t.Fatalf("create vm folder: %v", err)
	}

	all, err := f.VirtualMachineList(context.Background(), "*")
	if err != nil || len(all) == 0 {
		t.Fatalf("template VMs: %v (%d)", err, len(all))
	}
	return dc, f, all
}

func specFor(template string) CloneSpec {
	return CloneSpec{
		Name:           "ci-op-abc-12345-1",
		TemplatePath:   template,
		Datacenter:     "DC0",
		Cluster:        "DC0_C0",
		Folder:         "vm/nested",
		Datastore:      "",
		CPUs:           4,
		CoresPerSocket: 4,
		MemoryMiB:      8192,
		NestedHV:       true,
		Networks:       []string{"DC0_DVPG0"},
		Owner:          "ci-op-abc-12345",
		Lease:          "lease-abc-12345",
		JobNamespace:   "ci-op-abc123",
		DiskUnit:       0,
		DiskBytes:      1024 * 1024 * 1024 * 1024, // 1 TiB, the unit-2 data disk
	}
}

func TestCloneFromTemplateCreates(t *testing.T) {
	_, f, templates := startVCSim(t)
	ctx := context.Background()
	spec := specFor(templates[0].Name())

	vm, created, err := CloneFromTemplate(ctx, f, spec)
	if err != nil {
		t.Fatalf("CloneFromTemplate: %v", err)
	}
	if !created {
		t.Fatal("CloneFromTemplate reported created=false for a missing VM")
	}
	if vm == nil || vm.Name() != spec.Name {
		t.Fatalf("clone = %v, want %q", vm, spec.Name)
	}

	// The nested host needs hw v21, nested-HV and high shares: these are the
	// fields the Ansible sets and that are easy to lose (Appendix A rows 4-5).
	var props mo.VirtualMachine
	if err := vm.Properties(ctx, vm.Reference(), []string{"config"}, &props); err != nil {
		t.Fatalf("properties: %v", err)
	}
	if props.Config == nil {
		t.Fatal("cloned VM has no config")
	}
	// vcsim clones at the template's hardware version whatever the spec asks, so
	// version is asserted in TestConfigSpec; on a real vCenter the clone honours
	// it. CPU and memory are applied by vcsim and asserted here.
	if props.Config.Version == "" {
		t.Error("cloned VM has no hardware version at all")
	}
	if props.Config.Hardware.NumCPU != spec.CPUs {
		t.Errorf("numCPU = %d, want %d", props.Config.Hardware.NumCPU, spec.CPUs)
	}
	if int64(props.Config.Hardware.MemoryMB) != spec.MemoryMiB {
		t.Errorf("memoryMB = %d, want %d", props.Config.Hardware.MemoryMB, spec.MemoryMiB)
	}
	// Nested virtualisation is what makes an ESXi guest possible at all.
	extra := map[string]string{}
	for _, kv := range props.Config.ExtraConfig {
		if opt, ok := kv.(*vimtypes.OptionValue); ok {
			extra[opt.Key] = fmt.Sprint(opt.Value)
		}
	}
	// nestedHVEnabled is not asserted here: vcsim does not model it (it reads back
	// nil), and TestConfigSpec covers the spec field. It is the flag, not the
	// Ansible's vhv.enable extraConfig, because the hypervisor folds that into the
	// flag and drops the entry.
	// The value matters, not just the key: "FALSE" would pass a presence check
	// and produce a VM that cannot host ESXi.
	if extra["vvtd.enabled"] != "TRUE" {
		t.Errorf("vvtd extraConfig = %v, want TRUE", extra)
	}
	// The owner annotation is what lets teardown prove it may delete this VM.
	if !strings.Contains(props.Config.Annotation, OwnerAnnotation+"="+spec.Owner) {
		t.Errorf("annotation = %q, want it to carry %s=%s", props.Config.Annotation, OwnerAnnotation, spec.Owner)
	}
	// The job-namespace annotation is what lets the GC sweep prove the job is
	// gone without guessing a namespace from the environment name.
	if !strings.Contains(props.Config.Annotation, JobNamespaceAnnotation+"="+spec.JobNamespace) {
		t.Errorf("annotation = %q, want it to carry %s=%s", props.Config.Annotation, JobNamespaceAnnotation, spec.JobNamespace)
	}
}

func TestCloneFromTemplateIsIdempotent(t *testing.T) {
	_, f, templates := startVCSim(t)
	ctx := context.Background()
	spec := specFor(templates[0].Name())

	if _, _, err := CloneFromTemplate(ctx, f, spec); err != nil {
		t.Fatalf("first clone: %v", err)
	}
	_, created, err := CloneFromTemplate(ctx, f, spec)
	if err != nil {
		t.Fatalf("second clone: %v", err)
	}
	if created {
		t.Fatal("second clone reported created=true; not idempotent")
	}
}

func TestCloneFromTemplateAdoptsAnUnownedClone(t *testing.T) {
	_, f, templates := startVCSim(t)
	ctx := context.Background()
	spec := specFor(templates[0].Name())

	// The crash window is a VM that exists with no owner annotation: build it
	// by cloning with no Owner, then retry with one, as the interrupted run
	// would have been retried after it set the annotations in its spec.
	naked := specFor(templates[0].Name())
	naked.Owner = ""
	naked.Lease = ""
	naked.JobNamespace = ""
	if _, _, err := CloneFromTemplate(ctx, f, naked); err != nil {
		t.Fatalf("first clone: %v", err)
	}

	adopted, created, err := CloneFromTemplate(ctx, f, spec)
	if err != nil {
		t.Fatalf("retry over an unowned VM: %v", err)
	}
	if created {
		t.Fatal("retry reported created=true for an existing VM")
	}
	got, err := OwnershipOf(ctx, adopted)
	if err != nil {
		t.Fatalf("read ownership: %v", err)
	}
	if got.Owner != spec.Owner {
		t.Errorf("owner annotation = %q, want %q", got.Owner, spec.Owner)
	}
	if got.JobNamespace != spec.JobNamespace {
		t.Errorf("job-namespace annotation = %q, want %q", got.JobNamespace, spec.JobNamespace)
	}
}

func TestCloneFromTemplateRefusesAForeignOwner(t *testing.T) {
	_, f, templates := startVCSim(t)
	ctx := context.Background()
	spec := specFor(templates[0].Name())

	cloned, _, err := CloneFromTemplate(ctx, f, spec)
	if err != nil {
		t.Fatalf("first clone: %v", err)
	}
	task, err := cloned.Reconfigure(ctx, vimtypes.VirtualMachineConfigSpec{
		Annotation: OwnerAnnotation + "=ci-op-someone-else",
	})
	if err != nil {
		t.Fatalf("re-annotate: %v", err)
	}
	if err := task.Wait(ctx); err != nil {
		t.Fatalf("wait for re-annotate: %v", err)
	}

	_, _, err = CloneFromTemplate(ctx, f, spec)
	if err == nil {
		t.Fatal("CloneFromTemplate adopted a VM owned by another environment")
	}
	if !strings.Contains(err.Error(), "owned by") {
		t.Errorf("error %q does not name the owner", err)
	}
}

func TestCloneFromTemplateRequiresAName(t *testing.T) {
	_, f, _ := startVCSim(t)
	if _, _, err := CloneFromTemplate(context.Background(), f, CloneSpec{}); err == nil {
		t.Fatal("CloneFromTemplate accepted an empty spec")
	}
}

func TestResizeDisk(t *testing.T) {
	_, f, templates := startVCSim(t)
	ctx := context.Background()
	spec := specFor(templates[0].Name())
	vm, _, err := CloneFromTemplate(ctx, f, spec)
	if err != nil {
		t.Fatalf("clone: %v", err)
	}

	disks, err := Disks(ctx, vm)
	if err != nil {
		t.Fatalf("Disks: %v", err)
	}
	if len(disks) == 0 {
		t.Fatal("cloned VM has no disks")
	}
	unit := disks[0].UnitNumber

	want := int64(2 * 1024 * 1024 * 1024 * 1024) // 2 TiB
	if err := ResizeDisk(ctx, vm, unit, want); err != nil {
		t.Fatalf("ResizeDisk: %v", err)
	}
	after, err := Disks(ctx, vm)
	if err != nil {
		t.Fatalf("Disks after resize: %v", err)
	}
	for _, d := range after {
		if d.UnitNumber == unit {
			if d.CapacityBytes != want {
				t.Errorf("disk %d capacity = %d, want %d", unit, d.CapacityBytes, want)
			}
		}
	}
}

func TestResizeDiskRejectsMissingUnit(t *testing.T) {
	_, f, templates := startVCSim(t)
	ctx := context.Background()
	spec := specFor(templates[0].Name())
	vm, _, err := CloneFromTemplate(ctx, f, spec)
	if err != nil {
		t.Fatalf("clone: %v", err)
	}
	err = ResizeDisk(ctx, vm, 7, 1<<40)
	if err == nil {
		t.Fatal("ResizeDisk accepted a unit that does not exist")
	}
	if !strings.Contains(err.Error(), "7") {
		t.Errorf("error %q does not name the disk unit", err)
	}
	// EnsureDisk treats "no disk here" as the one resize outcome that asks for a
	// disk to be added; every other resize error must surface unchanged.
	if !errors.Is(err, errNoDiskAtUnit) {
		t.Errorf("missing-unit error %v is not errNoDiskAtUnit", err)
	}
}

func TestPowerOnAndState(t *testing.T) {
	_, f, templates := startVCSim(t)
	ctx := context.Background()
	spec := specFor(templates[0].Name())
	vm, _, err := CloneFromTemplate(ctx, f, spec)
	if err != nil {
		t.Fatalf("clone: %v", err)
	}

	state, err := State(ctx, vm)
	if err != nil {
		t.Fatalf("State: %v", err)
	}
	if state != vimtypes.VirtualMachinePowerStatePoweredOff {
		t.Fatalf("fresh clone is %s, want poweredOff", state)
	}

	if err := PowerOn(ctx, vm); err != nil {
		t.Fatalf("PowerOn: %v", err)
	}
	state, err = State(ctx, vm)
	if err != nil {
		t.Fatalf("State after power on: %v", err)
	}
	if state != vimtypes.VirtualMachinePowerStatePoweredOn {
		t.Fatalf("state = %s, want poweredOn", state)
	}

	// Powering on twice must be a no-op, because a retried reconcile will.
	if err := PowerOn(ctx, vm); err != nil {
		t.Fatalf("second PowerOn: %v", err)
	}
}

// The hardware intent is asserted here rather than through vcsim, which does not
// model every field: hw v21, nested-HV and high shares are the easy-to-lose
// parity rows (Appendix A 4-5).
func TestConfigSpec(t *testing.T) {
	spec := specFor("template")
	cfg := configSpec(spec)

	// The hardware version is not part of the reconfigure: vCenter accepts it and
	// ignores it, so it goes through UpgradeVM (see ApplyHardware).
	if cfg.Version != "" {
		t.Errorf("Version = %q, want it left out of the reconfigure", cfg.Version)
	}
	if cfg.NumCPUs != spec.CPUs || cfg.NumCoresPerSocket == nil || *cfg.NumCoresPerSocket != spec.CoresPerSocket {
		t.Errorf("cpu = %d cores=%v, want %d/%d", cfg.NumCPUs, cfg.NumCoresPerSocket, spec.CPUs, spec.CoresPerSocket)
	}
	if cfg.MemoryMB != spec.MemoryMiB {
		t.Errorf("MemoryMB = %d, want %d", cfg.MemoryMB, spec.MemoryMiB)
	}
	if cfg.CpuAllocation == nil || cfg.CpuAllocation.Shares == nil || cfg.CpuAllocation.Shares.Level != vimtypes.SharesLevelHigh {
		t.Error("cpu shares are not high")
	}
	if cfg.MemoryAllocation == nil || cfg.MemoryAllocation.Shares == nil || cfg.MemoryAllocation.Shares.Level != vimtypes.SharesLevelHigh {
		t.Error("memory shares are not high")
	}
	keys := map[string]string{}
	for _, kv := range cfg.ExtraConfig {
		if opt, ok := kv.(*vimtypes.OptionValue); ok {
			keys[opt.Key] = fmt.Sprint(opt.Value)
		}
	}
	if keys["vvtd.enabled"] != "TRUE" {
		t.Errorf("vvtd extraConfig = %v, want TRUE", keys)
	}
	if cfg.NestedHVEnabled == nil || !*cfg.NestedHVEnabled {
		t.Errorf("NestedHVEnabled = %v, want true", cfg.NestedHVEnabled)
	}

	off := specFor("template")
	off.NestedHV = false
	if got := configSpec(off); len(got.ExtraConfig) != 0 {
		t.Errorf("extraConfig set without NestedHV: %v", got.ExtraConfig)
	}
}

// ApplyHardware is what makes an OVF deploy usable as a nested host: the OVF's own
// hardware spec wins at deploy time, so nested virtualisation, hardware version and
// the CPU/memory the deployment target allows have to be applied afterwards.
func TestApplyHardwareReconfigures(t *testing.T) {
	_, f, templates := startVCSim(t)
	ctx := context.Background()
	spec := specFor(templates[0].Name())

	vmObj, _, err := CloneFromTemplate(ctx, f, spec)
	if err != nil {
		t.Fatalf("clone: %v", err)
	}
	spec.CPUs = 6
	spec.MemoryMiB = 12288
	if err := ApplyHardware(ctx, vmObj, spec); err != nil {
		t.Fatalf("ApplyHardware: %v", err)
	}

	var props mo.VirtualMachine
	if err := vmObj.Properties(ctx, vmObj.Reference(), []string{"config"}, &props); err != nil {
		t.Fatalf("properties: %v", err)
	}
	if props.Config.Hardware.NumCPU != 6 {
		t.Errorf("numCPU = %d, want 6", props.Config.Hardware.NumCPU)
	}
	if int64(props.Config.Hardware.MemoryMB) != 12288 {
		t.Errorf("memoryMB = %d, want 12288", props.Config.Hardware.MemoryMB)
	}
	extra := map[string]string{}
	for _, kv := range props.Config.ExtraConfig {
		if opt, ok := kv.(*vimtypes.OptionValue); ok {
			extra[opt.Key] = fmt.Sprint(opt.Value)
		}
	}
	if extra["vvtd.enabled"] != "TRUE" {
		t.Error("nested virtualisation was lost by the reconfigure")
	}
}

// EditDevice in govmomi also sends FileOperationReplace, and vSphere rejects a
// capacity change that carries one ("Invalid operation for device '0'"). vcsim
// does not model that rejection, so the spec itself is what gets asserted.
func TestEditSpecCarriesNoFileOperation(t *testing.T) {
	disk := &vimtypes.VirtualDisk{
		VirtualDevice: vimtypes.VirtualDevice{Key: -1, ControllerKey: 1000},
	}
	spec := editSpec(disk)
	if len(spec.DeviceChange) != 1 {
		t.Fatalf("editSpec produced %d changes, want 1", len(spec.DeviceChange))
	}
	change := spec.DeviceChange[0].GetVirtualDeviceConfigSpec()
	if change.Operation != vimtypes.VirtualDeviceConfigSpecOperationEdit {
		t.Errorf("operation = %q, want edit", change.Operation)
	}
	if change.FileOperation != "" {
		t.Errorf("file operation = %q, want none: vSphere rejects it with a capacity change", change.FileOperation)
	}
}

func TestEnsureDiskAddsADiskAtTheUnit(t *testing.T) {
	_, f, templates := startVCSim(t)
	ctx := context.Background()
	vm, _, err := CloneFromTemplate(ctx, f, specFor(templates[0].Name()))
	if err != nil {
		t.Fatalf("clone: %v", err)
	}

	const unit = int32(2)
	const want = int64(1024 * 1024 * 1024 * 1024)
	if err := EnsureDisk(ctx, vm, unit, want); err != nil {
		t.Fatalf("EnsureDisk: %v", err)
	}
	disks, err := Disks(ctx, vm)
	if err != nil {
		t.Fatalf("Disks: %v", err)
	}
	found := 0
	for _, d := range disks {
		if d.UnitNumber == unit {
			found++
			if d.CapacityBytes != want {
				t.Errorf("disk %d capacity = %d, want %d", unit, d.CapacityBytes, want)
			}
		}
	}
	if found != 1 {
		t.Fatalf("%d disks at unit %d, want 1", found, unit)
	}

	// Idempotent: the second call resizes nothing and adds nothing.
	if err := EnsureDisk(ctx, vm, unit, want); err != nil {
		t.Fatalf("second EnsureDisk: %v", err)
	}
	disks, err = Disks(ctx, vm)
	if err != nil {
		t.Fatalf("Disks after second call: %v", err)
	}
	found = 0
	for _, d := range disks {
		if d.UnitNumber == unit {
			found++
		}
	}
	if found != 1 {
		t.Errorf("%d disks at unit %d after a second call, want 1", found, unit)
	}
}

// A powered-on VM cannot be destroyed: vCenter refuses, the teardown blocks, and
// the environment's VMs are left behind for the next run to adopt.
func TestDestroyPowersOffFirst(t *testing.T) {
	_, f, templates := startVCSim(t)
	ctx := context.Background()
	spec := specFor(templates[0].Name())
	vmObj, _, err := CloneFromTemplate(ctx, f, spec)
	if err != nil {
		t.Fatalf("clone: %v", err)
	}
	if err := PowerOn(ctx, vmObj); err != nil {
		t.Fatalf("PowerOn: %v", err)
	}
	if err := Destroy(ctx, vmObj); err != nil {
		t.Fatalf("Destroy of a powered-on VM: %v", err)
	}
	if _, err := f.VirtualMachine(ctx, spec.Name); err == nil {
		t.Errorf("%q still exists after Destroy", spec.Name)
	}
}

// Teardown destroys only VMs it can prove it created. Host names are
// caller-supplied, so a name match says nothing: vcsim's own VM here stands in
// for a VM some other job made, and it must be refused rather than adopted.
func TestRequireOwnerGatesDestruction(t *testing.T) {
	_, f, templates := startVCSim(t)
	ctx := context.Background()

	owner, err := OwnerOf(ctx, templates[0])
	if err != nil {
		t.Fatalf("OwnerOf: %v", err)
	}
	if err := RequireOwner(templates[0].Name(), owner, "ci-op-abc-12345"); err == nil {
		t.Fatal("RequireOwner accepted a VM with no owner annotation")
	}

	spec := specFor(templates[0].Name())
	vmObj, _, err := CloneFromTemplate(ctx, f, spec)
	if err != nil {
		t.Fatalf("clone: %v", err)
	}
	owner, err = OwnerOf(ctx, vmObj)
	if err != nil {
		t.Fatalf("OwnerOf: %v", err)
	}
	if err := RequireOwner(spec.Name, owner, spec.Owner); err != nil {
		t.Fatalf("RequireOwner refused this environment's own VM: %v", err)
	}
	if err := Destroy(ctx, vmObj); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	if _, err := f.VirtualMachine(ctx, spec.Name); err == nil {
		t.Errorf("%q still exists after Destroy", spec.Name)
	}
}

// The other half of the crash window: the owner line was written but the lease
// and job-namespace lines were not. The retry must complete the set, because
// the sweep's second gate reads the job namespace off the VM.
func TestCloneFromTemplateRepairsAPartialAnnotationSet(t *testing.T) {
	_, f, templates := startVCSim(t)
	ctx := context.Background()
	spec := specFor(templates[0].Name())

	cloned, _, err := CloneFromTemplate(ctx, f, spec)
	if err != nil {
		t.Fatalf("first clone: %v", err)
	}
	task, err := cloned.Reconfigure(ctx, vimtypes.VirtualMachineConfigSpec{
		Annotation: OwnerAnnotation + "=" + spec.Owner,
	})
	if err != nil {
		t.Fatalf("partial re-annotate: %v", err)
	}
	if err := task.Wait(ctx); err != nil {
		t.Fatalf("wait for partial re-annotate: %v", err)
	}

	adopted, created, err := CloneFromTemplate(ctx, f, spec)
	if err != nil {
		t.Fatalf("retry over a partial annotation set: %v", err)
	}
	if created {
		t.Fatal("retry reported created=true for an existing VM")
	}
	got, err := OwnershipOf(ctx, adopted)
	if err != nil {
		t.Fatalf("read ownership: %v", err)
	}
	if got.Owner != spec.Owner || got.Lease != spec.Lease || got.JobNamespace != spec.JobNamespace {
		t.Errorf("annotations after repair = %+v, want the complete set", got)
	}
}
