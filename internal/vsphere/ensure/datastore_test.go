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
	"errors"
	"testing"
)

type fakeVMFSCreator struct {
	datastores []string
	devices    []VMFSDevice
	created    []string
	listErr    error
	createErr  error
	// inUse maps a canonical device name to the datastore already using it.
	inUse map[string]string
}

func (f *fakeVMFSCreator) Datastores(context.Context) ([]string, error) {
	return f.datastores, f.listErr
}

func (f *fakeVMFSCreator) CandidateDisks(context.Context) ([]VMFSDevice, error) {
	return f.devices, nil
}

func (f *fakeVMFSCreator) DatastoreOnDevice(_ context.Context, canonical string) (string, error) {
	return f.inUse[canonical], nil
}

func (f *fakeVMFSCreator) CreateVMFS(_ context.Context, name, canonical string) error {
	if f.createErr != nil {
		return f.createErr
	}
	f.created = append(f.created, name+"@"+canonical)
	return nil
}

func devices() []VMFSDevice {
	return []VMFSDevice{
		{CanonicalName: "naa.boot", DeviceCTD: []string{"vmhba0:C0:T0:L0"}, SizeBytes: 32 << 30},
		{CanonicalName: "t10.data", DeviceCTD: []string{"vmhba0:C0:T2:L0"}, SizeBytes: 512 << 30},
		{CanonicalName: "naa.huge", DeviceCTD: []string{"vmhba0:C0:T3:L0"}, SizeBytes: 4 << 40},
	}
}

// The Ansible names the datastore after the host IP and selects the disk by
// controller:target:device (create_datastore.yml:16-41); both have to hold.
func TestEnsureVmfsDatastoreCreatesOnTheSelectedDevice(t *testing.T) {
	f := &fakeVMFSCreator{devices: devices()}
	created, err := EnsureVmfsDatastore(context.Background(), f, VMFSDatastoreSpec{
		Name: "Datastore-10.0.0.5", DeviceCTD: "vmhba0:C0:T2:L0",
	})
	if err != nil {
		t.Fatalf("EnsureVmfsDatastore: %v", err)
	}
	if !created {
		t.Fatal("created = false for a missing datastore")
	}
	if len(f.created) != 1 || f.created[0] != "Datastore-10.0.0.5@t10.data" {
		t.Fatalf("created = %v, want the data disk", f.created)
	}
}

func TestEnsureVmfsDatastoreIsIdempotent(t *testing.T) {
	f := &fakeVMFSCreator{devices: devices(), datastores: []string{"Datastore-10.0.0.5"}}
	created, err := EnsureVmfsDatastore(context.Background(), f, VMFSDatastoreSpec{
		Name: "Datastore-10.0.0.5", DeviceCTD: "vmhba0:C0:T2:L0",
	})
	if err != nil {
		t.Fatalf("EnsureVmfsDatastore: %v", err)
	}
	if created {
		t.Fatal("created = true for an existing datastore")
	}
	if len(f.created) != 0 {
		t.Fatalf("created %v despite the datastore existing (DeviceCTD lookup was skipped?)", f.created)
	}
}

// Never format a disk we cannot identify: zero or ambiguous matches are errors.
func TestSelectDeviceRejectsNoMatch(t *testing.T) {
	_, err := SelectDevice(devices(), "vmhba0:C0:T9:L9", 0)
	if err == nil {
		t.Fatal("SelectDevice accepted a CTD with no matching disk")
	}
}

func TestSelectDeviceRejectsAmbiguity(t *testing.T) {
	devs := append(devices(), VMFSDevice{
		CanonicalName: "t10.other", DeviceCTD: []string{"vmhba0:C0:T2:L0"}, SizeBytes: 1 << 40,
	})
	_, err := SelectDevice(devs, "vmhba0:C0:T2:L0", 0)
	if err == nil {
		t.Fatal("SelectDevice accepted an ambiguous CTD")
	}
}

func TestSelectDeviceRejectsATooSmallDisk(t *testing.T) {
	_, err := SelectDevice(devices(), "vmhba0:C0:T0:L0", 100<<30)
	if err == nil {
		t.Fatal("SelectDevice accepted a disk smaller than the minimum")
	}
}

func TestSelectDeviceMatchesCaseInsensitively(t *testing.T) {
	d, err := SelectDevice(devices(), "VMHBA0:C0:T2:L0", 0)
	if err != nil {
		t.Fatalf("SelectDevice: %v", err)
	}
	if d.CanonicalName != "t10.data" {
		t.Fatalf("selected %q, want t10.data", d.CanonicalName)
	}
}

func TestEnsureVmfsDatastoreValidatesInput(t *testing.T) {
	cases := map[string]struct {
		creator VMFSCreator
		spec    VMFSDatastoreSpec
	}{
		"no creator": {nil, VMFSDatastoreSpec{Name: "d", DeviceCTD: "x"}},
		"no name":    {&fakeVMFSCreator{}, VMFSDatastoreSpec{DeviceCTD: "x"}},
		"no device":  {&fakeVMFSCreator{}, VMFSDatastoreSpec{Name: "d"}},
	}
	for name, tc := range cases {
		if _, err := EnsureVmfsDatastore(context.Background(), tc.creator, tc.spec); err == nil {
			t.Errorf("EnsureVmfsDatastore accepted a spec with %s", name)
		}
	}
}

func TestEnsureVmfsDatastoreReportsAListFailure(t *testing.T) {
	f := &fakeVMFSCreator{listErr: errors.New("host unreachable")}
	if _, err := EnsureVmfsDatastore(context.Background(), f, VMFSDatastoreSpec{
		Name: "d", DeviceCTD: "vmhba0:C0:T2:L0",
	}); err == nil {
		t.Fatal("EnsureVmfsDatastore swallowed a datastore-list failure")
	}
}

// A device that already backs a datastore must never be formatted again: on a
// shared LUN that destroys another environment's storage.
func TestEnsureVmfsDatastoreRefusesAUsedDevice(t *testing.T) {
	f := &fakeVMFSCreator{
		devices: devices(),
		inUse:   map[string]string{"t10.data": "Datastore-other"},
	}
	_, err := EnsureVmfsDatastore(context.Background(), f, VMFSDatastoreSpec{
		Name: "Datastore-10.0.0.5", DeviceCTD: "vmhba0:C0:T2:L0",
	})
	if err == nil {
		t.Fatal("EnsureVmfsDatastore formatted a device that already backs a datastore")
	}
	if len(f.created) != 0 {
		t.Fatalf("created %v despite the device being in use", f.created)
	}
}

func TestEnsureVmfsDatastoreReportsACreateFailure(t *testing.T) {
	f := &fakeVMFSCreator{devices: devices(), createErr: errors.New("vmfs version unsupported")}
	if _, err := EnsureVmfsDatastore(context.Background(), f, VMFSDatastoreSpec{
		Name: "d", DeviceCTD: "vmhba0:C0:T2:L0",
	}); err == nil {
		t.Fatal("EnsureVmfsDatastore swallowed a create failure")
	}
}
