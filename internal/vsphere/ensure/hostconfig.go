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
	"slices"
	"strings"

	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/property"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/mo"
	vimtypes "github.com/vmware/govmomi/vim25/types"
)

// HighPerformance is the power management policy the Ansible sets on every
// nested host (addhosts_vcenter.yml:115-119).
const HighPerformance = "high-performance"

// powerPolicyShortNames maps a policy name to the short name ESXi reports in
// PowerSystemCapability.availablePolicy. ESXi has no policy called
// "high-performance": it lists the same policy as "static", and the keys are not
// stable across releases, so the key is looked up rather than assumed.
var powerPolicyShortNames = map[string]string{
	"high-performance": "static",
	"balanced":         "dynamic",
	"low-power":        "low",
	"custom":           "custom",
}

// EnsurePowerPolicy sets a host's power management policy, writing only when the
// host reports a different one.
func EnsurePowerPolicy(ctx context.Context, host *object.HostSystem, policy string) (bool, error) {
	cm, err := hostConfigManager(ctx, host)
	if err != nil {
		return false, err
	}
	if cm.PowerSystem == nil {
		return false, fmt.Errorf("ensure: host %q has no power system", host.Name())
	}
	var system mo.HostPowerSystem
	if err := property.DefaultCollector(host.Client()).RetrieveOne(ctx, *cm.PowerSystem, []string{"capability", "info"}, &system); err != nil {
		return false, fmt.Errorf("ensure: power system of host %q: %w", host.Name(), err)
	}
	key, err := powerPolicyKey(system.Capability, policy)
	if err != nil {
		return false, fmt.Errorf("ensure: host %q: %w", host.Name(), err)
	}
	if system.Info.CurrentPolicy.Key == key {
		return false, nil
	}
	if _, err := methods.ConfigurePowerPolicy(ctx, host.Client(), &vimtypes.ConfigurePowerPolicy{
		This: *cm.PowerSystem,
		Key:  key,
	}); err != nil {
		return false, fmt.Errorf("ensure: set the power policy of host %q to %q: %w", host.Name(), policy, err)
	}
	return true, nil
}

// powerPolicyKey resolves a policy name to the key ConfigurePowerPolicy takes.
func powerPolicyKey(capability vimtypes.PowerSystemCapability, policy string) (int32, error) {
	name := strings.TrimSpace(policy)
	if name == "" {
		return 0, fmt.Errorf("a power policy is required")
	}
	if short, ok := powerPolicyShortNames[strings.ToLower(name)]; ok {
		name = short
	}
	var available []string
	for _, p := range capability.AvailablePolicy {
		if strings.EqualFold(p.ShortName, name) || strings.EqualFold(p.Name, name) {
			return p.Key, nil
		}
		available = append(available, p.ShortName)
	}
	return 0, fmt.Errorf("power policy %q is not available (the host offers %s)", policy, strings.Join(available, ", "))
}

// AutoStartSpec is a host's auto-start system defaults. The stop action is a
// string because vSphere models it as an enum: a bool cannot express
// guestShutdown.
type AutoStartSpec struct {
	// Enabled turns the auto-start manager on.
	Enabled bool
	// StartDelay is the default delay before starting the next VM, in seconds.
	StartDelay int32
	// StopAction is one of none, systemDefault, powerOn, powerOff,
	// guestShutdown or suspend.
	StopAction string
	// WaitForHeartbeat waits for a VM's heartbeat before starting the next one.
	WaitForHeartbeat bool
}

// EnsureHostAutoStart sets a host's auto-start system defaults, writing only when
// they differ.
//
// The per-VM entries are carried over: ReconfigureAutostart takes the whole
// config, and sending only defaults would delete every VM's start order.
func EnsureHostAutoStart(ctx context.Context, host *object.HostSystem, defaults AutoStartSpec) (bool, error) {
	want, err := autoStartDefaults(defaults)
	if err != nil {
		return false, fmt.Errorf("ensure: host %q: %w", host.Name(), err)
	}
	cm, err := hostConfigManager(ctx, host)
	if err != nil {
		return false, err
	}
	if cm.AutoStartManager == nil {
		return false, fmt.Errorf("ensure: host %q has no auto-start manager", host.Name())
	}
	var manager mo.HostAutoStartManager
	if err := property.DefaultCollector(host.Client()).RetrieveOne(ctx, *cm.AutoStartManager, []string{"config"}, &manager); err != nil {
		return false, fmt.Errorf("ensure: auto-start config of host %q: %w", host.Name(), err)
	}
	if autoStartMatches(manager.Config.Defaults, want) {
		return false, nil
	}
	spec := manager.Config
	spec.Defaults = want
	if _, err := methods.ReconfigureAutostart(ctx, host.Client(), &vimtypes.ReconfigureAutostart{
		This: *cm.AutoStartManager,
		Spec: spec,
	}); err != nil {
		return false, fmt.Errorf("ensure: set the auto-start defaults of host %q: %w", host.Name(), err)
	}
	return true, nil
}

// autoStartDefaults builds the request's Defaults, refusing an action vSphere
// would reject.
func autoStartDefaults(spec AutoStartSpec) (*vimtypes.AutoStartDefaults, error) {
	action := vimtypes.AutoStartAction(spec.StopAction)
	if !slices.Contains(action.Values(), action) {
		return nil, fmt.Errorf("auto-start stop action %q is not one of %v", spec.StopAction, action.Strings())
	}
	return &vimtypes.AutoStartDefaults{
		Enabled:          vimtypes.NewBool(spec.Enabled),
		StartDelay:       spec.StartDelay,
		StopAction:       spec.StopAction,
		WaitForHeartbeat: vimtypes.NewBool(spec.WaitForHeartbeat),
	}, nil
}

// autoStartMatches reports whether the host already has these defaults. An unset
// field on the host means "not configured", which never matches.
func autoStartMatches(current, want *vimtypes.AutoStartDefaults) bool {
	if current == nil {
		return false
	}
	return current.Enabled != nil && *current.Enabled == *want.Enabled &&
		current.WaitForHeartbeat != nil && *current.WaitForHeartbeat == *want.WaitForHeartbeat &&
		current.StartDelay == want.StartDelay &&
		current.StopAction == want.StopAction
}

// NicTypeVmotion is the VirtualNicManager nic type that carries vMotion
// traffic.
const NicTypeVmotion = "vmotion"

// MaintenanceExitTimeoutSeconds is how long vCenter may take to evacuate a host
// out of maintenance mode. The Ansible passes 3600 (addhosts_vcenter.yml:192).
const MaintenanceExitTimeoutSeconds int32 = 3600

// EnsureHostVmotion selects a vmkernel device for vMotion traffic, writing only
// when the host does not already carry it there.
//
// vmk0 is the management vmkernel on vSwitch0's "Management Network"
// portgroup, and it is the only vmkernel a freshly added nested host has
// (addhosts_vcenter.yml:178-190).
func EnsureHostVmotion(ctx context.Context, host *object.HostSystem, device string) (bool, error) {
	cm, err := hostConfigManager(ctx, host)
	if err != nil {
		return false, err
	}
	if cm.VirtualNicManager == nil {
		return false, fmt.Errorf("ensure: host %q has no virtual NIC manager", host.Name())
	}
	manager := object.NewHostVirtualNicManager(host.Client(), *cm.VirtualNicManager, host.Reference())
	selected, err := selectVmotionVnic(ctx, manager, device)
	if err != nil {
		return false, fmt.Errorf("ensure: host %q: %w", host.Name(), err)
	}
	return selected, nil
}

// vnicSelector is the part of object.HostVirtualNicManager vMotion needs.
type vnicSelector interface {
	Info(context.Context) (*vimtypes.HostVirtualNicManagerInfo, error)
	SelectVnic(ctx context.Context, nicType string, device string) error
}

// selectVmotionVnic reports whether it had to select device for vMotion traffic.
func selectVmotionVnic(ctx context.Context, manager vnicSelector, device string) (bool, error) {
	info, err := manager.Info(ctx)
	if err != nil {
		return false, fmt.Errorf("virtual NIC manager: %w", err)
	}
	selected, err := vnicSelected(info, NicTypeVmotion, device)
	if err != nil {
		return false, err
	}
	if selected {
		return false, nil
	}
	if err := manager.SelectVnic(ctx, NicTypeVmotion, device); err != nil {
		return false, fmt.Errorf("select %s for %s traffic: %w", device, NicTypeVmotion, err)
	}
	return true, nil
}

// vnicSelected reports whether device already carries traffic of nicType.
// SelectedVnic holds the *candidate* keys, not device names, so the device is
// matched to its candidate before the keys are compared.
func vnicSelected(info *vimtypes.HostVirtualNicManagerInfo, nicType, device string) (bool, error) {
	if info == nil {
		return false, fmt.Errorf("the host reported no virtual NIC configuration")
	}
	for _, config := range info.NetConfig {
		if config.NicType != nicType {
			continue
		}
		for _, candidate := range config.CandidateVnic {
			if candidate.Device == device {
				return slices.Contains(config.SelectedVnic, candidate.Key), nil
			}
		}
		return false, fmt.Errorf("%s is not a candidate for %s traffic", device, nicType)
	}
	return false, fmt.Errorf("the host supports no %s traffic", nicType)
}

// EnsureHostNotInMaintenance takes a host out of maintenance mode. A host in
// maintenance runs no VMs, so every placement the installer asks for would
// fail; the Ansible exits maintenance once the host settings are applied
// (addhosts_vcenter.yml:192-199).
func EnsureHostNotInMaintenance(ctx context.Context, host *object.HostSystem) (bool, error) {
	var props mo.HostSystem
	if err := host.Properties(ctx, host.Reference(), []string{"runtime.inMaintenanceMode"}, &props); err != nil {
		return false, fmt.Errorf("ensure: maintenance state of host %q: %w", host.Name(), err)
	}
	if !props.Runtime.InMaintenanceMode {
		return false, nil
	}
	task, err := host.ExitMaintenanceMode(ctx, MaintenanceExitTimeoutSeconds)
	if err != nil {
		return false, fmt.Errorf("ensure: exit maintenance mode on host %q: %w", host.Name(), err)
	}
	if err := task.Wait(ctx); err != nil {
		return false, fmt.Errorf("ensure: wait for host %q to leave maintenance mode: %w", host.Name(), err)
	}
	return true, nil
}

// RescanHba rescans a host's host bus adapters and refreshes its storage
// inventory. The Ansible rescans before it looks for the disk to format
// (addhosts_vcenter.yml:141-145): a freshly added host can be missing the disk
// its data VMDK was attached as, and the datastore step would find nothing.
//
// Both calls are synchronous in the vSphere API, not tasks, so there is nothing
// to wait on.
func RescanHba(ctx context.Context, storage *object.HostStorageSystem) error {
	if err := storage.RescanAllHba(ctx); err != nil {
		return fmt.Errorf("ensure: rescan the HBAs of host %q: %w", storage.Reference().Value, err)
	}
	if err := storage.Refresh(ctx); err != nil {
		return fmt.Errorf("ensure: refresh the storage of host %q: %w", storage.Reference().Value, err)
	}
	return nil
}

// hostConfigManager reads a host's configManager. The power system and the
// auto-start manager are only reachable through it: object.HostConfigManager has
// helpers for neither.
func hostConfigManager(ctx context.Context, host *object.HostSystem) (vimtypes.HostConfigManager, error) {
	var props mo.HostSystem
	if err := host.Properties(ctx, host.Reference(), []string{"configManager"}, &props); err != nil {
		return vimtypes.HostConfigManager{}, fmt.Errorf("ensure: config manager of host %q: %w", host.Name(), err)
	}
	return props.ConfigManager, nil
}
