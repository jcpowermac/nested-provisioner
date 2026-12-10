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
	"reflect"
	"strings"
	"testing"

	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/vim25/mo"
	vimtypes "github.com/vmware/govmomi/vim25/types"
)

// vcsim implements HostStorageSystem.RescanAllHba by swapping in a disk
// inventory that includes Fibre Channel adapters, so the rescan is observable:
// the host sees an HBA it did not have before.
func TestRescanHbaRefreshesTheHostInventory(t *testing.T) {
	_, f := startVCSim(t)
	ctx := context.Background()
	if _, err := DatacenterByName(ctx, f, "DC0"); err != nil {
		t.Fatalf("datacenter: %v", err)
	}
	host, err := HostSystemOf(ctx, f, "DC0_C0_H0")
	if err != nil {
		t.Fatalf("host: %v", err)
	}
	if before := hbaDevices(t, ctx, host); before["vmhba2"] {
		t.Fatalf("the host already has vmhba2 before the rescan: %v", before)
	}

	storage, err := host.ConfigManager().StorageSystem(ctx)
	if err != nil {
		t.Fatalf("storage system: %v", err)
	}
	if err := RescanHba(ctx, storage); err != nil {
		t.Fatalf("RescanHba: %v", err)
	}

	// Read through the host rather than the storage system: config.storageDevice
	// is the inventory the datastore step reads.
	var props mo.HostSystem
	if err := host.Properties(ctx, host.Reference(), []string{"config.storageDevice.hostBusAdapter"}, &props); err != nil {
		t.Fatalf("host HBAs: %v", err)
	}
	var fibreChannel bool
	for _, hba := range props.Config.StorageDevice.HostBusAdapter {
		if _, ok := hba.(*vimtypes.HostFibreChannelHba); ok {
			fibreChannel = true
		}
	}
	if !fibreChannel {
		t.Errorf("no Fibre Channel HBA after the rescan: %v", hbaDevices(t, ctx, host))
	}
}

func hbaDevices(t *testing.T, ctx context.Context, host *object.HostSystem) map[string]bool {
	t.Helper()
	var props mo.HostSystem
	if err := host.Properties(ctx, host.Reference(), []string{"config.storageDevice.hostBusAdapter"}, &props); err != nil {
		t.Fatalf("host HBAs: %v", err)
	}
	out := map[string]bool{}
	for _, hba := range props.Config.StorageDevice.HostBusAdapter {
		out[hba.GetHostHostBusAdapter().Device] = true
	}
	return out
}

// The Ansible names the policy high-performance; ESXi calls the same policy
// static, and only the key is accepted by the API.
func TestPowerPolicyKeyResolvesThePolicyNames(t *testing.T) {
	capability := vimtypes.PowerSystemCapability{AvailablePolicy: []vimtypes.HostPowerPolicy{
		{Key: 1, Name: "PowerPolicy.static.name", ShortName: "static"},
		{Key: 2, Name: "PowerPolicy.dynamic.name", ShortName: "dynamic"},
		{Key: 3, Name: "PowerPolicy.low.name", ShortName: "low"},
		{Key: 4, Name: "PowerPolicy.custom.name", ShortName: "custom"},
	}}
	for _, tc := range []struct {
		policy string
		want   int32
	}{
		{"high-performance", 1},
		{"balanced", 2},
		{"low-power", 3},
		{"custom", 4},
		{"static", 1},
		{"High-Performance", 1},
	} {
		got, err := powerPolicyKey(capability, tc.policy)
		if err != nil {
			t.Errorf("powerPolicyKey(%q): %v", tc.policy, err)
			continue
		}
		if got != tc.want {
			t.Errorf("powerPolicyKey(%q) = %d, want %d", tc.policy, got, tc.want)
		}
	}
}

func TestPowerPolicyKeyRejectsAnUnknownPolicy(t *testing.T) {
	capability := vimtypes.PowerSystemCapability{AvailablePolicy: []vimtypes.HostPowerPolicy{
		{Key: 1, Name: "PowerPolicy.static.name", ShortName: "static"},
	}}
	if _, err := powerPolicyKey(capability, "turbo"); err == nil {
		t.Fatal("powerPolicyKey accepted a policy the host does not offer")
	}
	if _, err := powerPolicyKey(capability, ""); err == nil {
		t.Fatal("powerPolicyKey accepted an empty policy")
	}
}

func TestAutoStartDefaultsRejectsAnUnknownStopAction(t *testing.T) {
	if _, err := autoStartDefaults(AutoStartSpec{StopAction: "shutdown"}); err == nil {
		t.Fatal("autoStartDefaults accepted a stop action vSphere does not have")
	}
	want, err := autoStartDefaults(AutoStartSpec{Enabled: true, StartDelay: 100, StopAction: "guestShutdown", WaitForHeartbeat: true})
	if err != nil {
		t.Fatalf("autoStartDefaults: %v", err)
	}
	if !*want.Enabled || want.StartDelay != 100 || !*want.WaitForHeartbeat || want.StopAction != "guestShutdown" {
		t.Errorf("autoStartDefaults = %+v", want)
	}
}

// The idempotency of EnsureHostAutoStart is this comparison: every field it
// writes has to be one it also reads back.
func TestAutoStartMatchesDetectsEveryDifference(t *testing.T) {
	current := &vimtypes.AutoStartDefaults{
		Enabled:          vimtypes.NewBool(true),
		StartDelay:       100,
		StopAction:       "guestShutdown",
		WaitForHeartbeat: vimtypes.NewBool(true),
	}
	same := *current
	if !autoStartMatches(current, &same) {
		t.Fatal("autoStartMatches reported a difference between identical defaults")
	}
	if autoStartMatches(nil, current) {
		t.Error("autoStartMatches matched unset defaults")
	}
	for name, mutate := range map[string]func(*vimtypes.AutoStartDefaults){
		"enabled":          func(d *vimtypes.AutoStartDefaults) { d.Enabled = vimtypes.NewBool(false) },
		"startDelay":       func(d *vimtypes.AutoStartDefaults) { d.StartDelay = 120 },
		"stopAction":       func(d *vimtypes.AutoStartDefaults) { d.StopAction = "powerOff" },
		"waitForHeartbeat": func(d *vimtypes.AutoStartDefaults) { d.WaitForHeartbeat = vimtypes.NewBool(false) },
		"enabled unset":    func(d *vimtypes.AutoStartDefaults) { d.Enabled = nil },
		"heartbeat unset":  func(d *vimtypes.AutoStartDefaults) { d.WaitForHeartbeat = nil },
	} {
		other := *current
		mutate(&other)
		if autoStartMatches(&other, current) {
			t.Errorf("autoStartMatches matched despite a different %s", name)
		}
	}
}

// vcsim models EnterMaintenanceMode and ExitMaintenanceMode against
// runtime.inMaintenanceMode, so the exit is observable: the flag flips and the
// second call has nothing to do.
func TestEnsureHostNotInMaintenanceExitsAndIsIdempotent(t *testing.T) {
	_, f := startVCSim(t)
	ctx := context.Background()
	if _, err := DatacenterByName(ctx, f, "DC0"); err != nil {
		t.Fatalf("datacenter: %v", err)
	}
	host, err := HostSystemOf(ctx, f, "DC0_C0_H0")
	if err != nil {
		t.Fatalf("host: %v", err)
	}
	task, err := host.EnterMaintenanceMode(ctx, 60, false, nil)
	if err != nil {
		t.Fatalf("EnterMaintenanceMode: %v", err)
	}
	if err := task.Wait(ctx); err != nil {
		t.Fatalf("wait for maintenance mode: %v", err)
	}
	if inMaintenance(t, ctx, host) != true {
		t.Fatal("the host is not in maintenance mode after entering it")
	}

	exited, err := EnsureHostNotInMaintenance(ctx, host)
	if err != nil {
		t.Fatalf("EnsureHostNotInMaintenance: %v", err)
	}
	if !exited {
		t.Fatal("EnsureHostNotInMaintenance reported exited=false for a host in maintenance")
	}
	if inMaintenance(t, ctx, host) {
		t.Fatal("the host is still in maintenance mode")
	}

	again, err := EnsureHostNotInMaintenance(ctx, host)
	if err != nil {
		t.Fatalf("second call: %v", err)
	}
	if again {
		t.Fatal("EnsureHostNotInMaintenance is not idempotent")
	}
}

func inMaintenance(t *testing.T, ctx context.Context, host *object.HostSystem) bool {
	t.Helper()
	var props mo.HostSystem
	if err := host.Properties(ctx, host.Reference(), []string{"runtime.inMaintenanceMode"}, &props); err != nil {
		t.Fatalf("maintenance state: %v", err)
	}
	return props.Runtime.InMaintenanceMode
}

// vcsim's model hosts report a "management" NetConfig only: the full ESXi
// template's "vmotion" entry is not part of the model, and SelectVnicForNicType
// is not implemented at all. The read path is real, so a host without the nic
// type fails instead of being reported as configured.
func TestEnsureHostVmotionFailsWhenTheHostOffersNoVmotionNicType(t *testing.T) {
	_, f := startVCSim(t)
	ctx := context.Background()
	if _, err := DatacenterByName(ctx, f, "DC0"); err != nil {
		t.Fatalf("datacenter: %v", err)
	}
	host, err := HostSystemOf(ctx, f, "DC0_C0_H0")
	if err != nil {
		t.Fatalf("host: %v", err)
	}
	created, err := EnsureHostVmotion(ctx, host, "vmk0")
	if err == nil {
		t.Fatal("EnsureHostVmotion reported success on a host that offers no vmotion nic type")
	}
	if created {
		t.Fatal("EnsureHostVmotion reported created=true for a failed selection")
	}
	if want := "supports no " + NicTypeVmotion; !strings.Contains(err.Error(), want) {
		t.Fatalf("the error does not report the missing nic type (%q): %v", want, err)
	}
}

// recordingVnicSelector is the write half of the vMotion step: it records
// whether SelectVnic was called, which vcsim cannot show.
type recordingVnicSelector struct {
	info    vimtypes.HostVirtualNicManagerInfo
	selects []string
}

func (r *recordingVnicSelector) Info(context.Context) (*vimtypes.HostVirtualNicManagerInfo, error) {
	return &r.info, nil
}

func (r *recordingVnicSelector) SelectVnic(_ context.Context, nicType, device string) error {
	r.selects = append(r.selects, nicType+"/"+device)
	return nil
}

// The write is the point of the step: vmk0 must be selected when nothing is,
// and left alone when it already carries vMotion.
func TestSelectVmotionVnicWritesOnlyWhenNeeded(t *testing.T) {
	ctx := context.Background()
	manager := &recordingVnicSelector{info: vimtypes.HostVirtualNicManagerInfo{
		NetConfig: []vimtypes.VirtualNicManagerNetConfig{{
			NicType:       NicTypeVmotion,
			CandidateVnic: []vimtypes.HostVirtualNic{vmkVnic(NicTypeVmotion, "vmk0")},
		}},
	}}

	selected, err := selectVmotionVnic(ctx, manager, "vmk0")
	if err != nil {
		t.Fatalf("selectVmotionVnic: %v", err)
	}
	if !selected {
		t.Fatal("selectVmotionVnic reported nothing to do for an unselected vmk0")
	}
	if want := []string{NicTypeVmotion + "/vmk0"}; !reflect.DeepEqual(manager.selects, want) {
		t.Fatalf("SelectVnic calls = %v, want %v", manager.selects, want)
	}

	manager.info.NetConfig[0].SelectedVnic = []string{vmkVnic(NicTypeVmotion, "vmk0").Key}
	manager.selects = nil
	selected, err = selectVmotionVnic(ctx, manager, "vmk0")
	if err != nil {
		t.Fatalf("selectVmotionVnic on a selected device: %v", err)
	}
	if selected {
		t.Fatal("selectVmotionVnic selected an already-selected device")
	}
	if len(manager.selects) != 0 {
		t.Fatalf("selectVmotionVnic wrote when nothing needed changing: %v", manager.selects)
	}
}

// vmkVnic is the candidate entry a host reports for a device and nic type.
func vmkVnic(nicType, device string) vimtypes.HostVirtualNic {
	return vimtypes.HostVirtualNic{Device: device, Key: nicType + ".key-vim.host.VirtualNic-" + device}
}

func TestVnicSelected(t *testing.T) {
	info := &vimtypes.HostVirtualNicManagerInfo{NetConfig: []vimtypes.VirtualNicManagerNetConfig{
		{
			NicType: "vmotion",
			CandidateVnic: []vimtypes.HostVirtualNic{
				vmkVnic(NicTypeVmotion, "vmk0"),
				vmkVnic(NicTypeVmotion, "vmk1"),
			},
		},
	}}

	selected, err := vnicSelected(info, NicTypeVmotion, "vmk0")
	if err != nil {
		t.Fatalf("vnicSelected: %v", err)
	}
	if selected {
		t.Error("vnicSelected reported an unselected device as selected")
	}

	info.NetConfig[0].SelectedVnic = []string{vmkVnic(NicTypeVmotion, "vmk1").Key}
	selected, err = vnicSelected(info, NicTypeVmotion, "vmk0")
	if err != nil {
		t.Fatalf("vnicSelected: %v", err)
	}
	if selected {
		t.Error("vnicSelected reported vmk0 as selected while vmk1 carries the traffic")
	}

	info.NetConfig[0].SelectedVnic = []string{vmkVnic(NicTypeVmotion, "vmk0").Key}
	selected, err = vnicSelected(info, NicTypeVmotion, "vmk0")
	if err != nil {
		t.Fatalf("vnicSelected: %v", err)
	}
	if !selected {
		t.Error("vnicSelected missed the selected device")
	}

	if _, err := vnicSelected(info, NicTypeVmotion, "vmk9"); err == nil {
		t.Error("vnicSelected accepted a device the host does not offer")
	}
	if _, err := vnicSelected(info, "vsan", "vmk0"); err == nil {
		t.Error("vnicSelected accepted a nic type the host does not offer")
	}
	if _, err := vnicSelected(nil, NicTypeVmotion, "vmk0"); err == nil {
		t.Error("vnicSelected accepted an empty configuration")
	}
}
