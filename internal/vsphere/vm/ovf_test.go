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
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/ovf"
	"github.com/vmware/govmomi/simulator"
	vimtypes "github.com/vmware/govmomi/vim25/types"

	"github.com/vmware/govmomi"
)

// minimalOVF is a descriptor with no disks: enough for CreateImportSpec and
// ImportVApp, and nothing to upload.
const minimalOVF = `<?xml version="1.0" encoding="UTF-8"?>
<Envelope xmlns="http://schemas.dmtf.org/ovf/envelope/1"
          xmlns:ovf="http://schemas.dmtf.org/ovf/envelope/1"
          xmlns:rasd="http://schemas.dmtf.org/wbem/wscim/1/cim-schema/2/CIM_ResourceAllocationSettingData"
          xmlns:vssd="http://schemas.dmtf.org/wbem/wscim/1/cim-schema/2/CIM_VirtualSystemSettingData">
  <References/>
  <DiskSection/>
  <NetworkSection>
    <Info>Networks</Info>
    <Network ovf:name="VM Network"><Description>the deployment network</Description></Network>
  </NetworkSection>
  <VirtualSystem ovf:id="nested-template">
    <Info>nested appliance template</Info>
    <ProductSection>
      <Info>vApp properties</Info>
      <Property ovf:key="guestinfo.password" ovf:type="string" ovf:value="" ovf:userConfigurable="true"/>
      <Property ovf:key="domain" ovf:type="string" ovf:value="vsphere.local" ovf:userConfigurable="true"/>
    </ProductSection>
    <VirtualHardwareSection>
      <System>
        <vssd:InstanceID>0</vssd:InstanceID>
        <vssd:VirtualSystemType>vmx-21</vssd:VirtualSystemType>
      </System>
      <Item>
        <rasd:InstanceID>1</rasd:InstanceID>
        <rasd:ResourceType>3</rasd:ResourceType>
        <rasd:VirtualQuantity>4</rasd:VirtualQuantity>
      </Item>
      <Item>
        <rasd:InstanceID>2</rasd:InstanceID>
        <rasd:ResourceType>4</rasd:ResourceType>
        <rasd:VirtualQuantity>8192</rasd:VirtualQuantity>
      </Item>
      <Item>
        <rasd:InstanceID>3</rasd:InstanceID>
        <rasd:ResourceType>10</rasd:ResourceType>
        <rasd:ResourceSubType>VmxNet3</rasd:ResourceSubType>
        <rasd:AutomaticAllocation>true</rasd:AutomaticAllocation>
        <rasd:Connection>VM Network</rasd:Connection>
      </Item>
    </VirtualHardwareSection>
  </VirtualSystem>
</Envelope>`

func startVCSimWithFolder(t *testing.T) (*govmomi.Client, *find.Finder) {
	t.Helper()
	m := simulator.VPX()
	m.Datacenter = 1
	m.Cluster = 1
	m.Host = 1
	m.Machine = 0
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
	folders, err := dc.Folders(context.Background())
	if err != nil {
		t.Fatalf("folders: %v", err)
	}
	if _, err := folders.VmFolder.CreateFolder(context.Background(), "nested"); err != nil {
		t.Fatalf("create folder: %v", err)
	}
	return c, f
}

func TestDeployFromOvfCreatesAVM(t *testing.T) {
	c, f := startVCSimWithFolder(t)
	ctx := context.Background()

	descriptor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(minimalOVF))
	}))
	t.Cleanup(descriptor.Close)

	spec := OVFSpec{
		Name:             "esxi-template",
		OVFURL:           descriptor.URL + "/esxi.ovf",
		Folder:           "vm/nested",
		Datacenter:       "DC0",
		Cluster:          "DC0_C0",
		DeploymentOption: "tiny",
		Properties: map[string]string{
			"guestinfo.password": "hunter2",
			"domain":             "vsphere.local",
		},
		Networks: []string{"VM Network"},
	}

	vmObj, created, err := DeployFromOvf(ctx, c.Client, f, spec)
	if err != nil {
		t.Fatalf("DeployFromOvf: %v", err)
	}
	if !created {
		t.Fatal("DeployFromOvf reported created=false")
	}
	if vmObj == nil || vmObj.Name() != spec.Name {
		t.Fatalf("deployed VM = %v, want %q", vmObj, spec.Name)
	}
}

func TestDeployFromOvfIsIdempotent(t *testing.T) {
	c, f := startVCSimWithFolder(t)
	ctx := context.Background()
	descriptor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(minimalOVF))
	}))
	t.Cleanup(descriptor.Close)

	spec := OVFSpec{
		Name: "esxi-template", OVFURL: descriptor.URL + "/esxi.ovf",
		Folder: "vm/nested", Datacenter: "DC0", Cluster: "DC0_C0",
		Owner:        "ci-op-abc-1",
		Lease:        "lease-1",
		JobNamespace: "ci-op-abc123",
	}
	if _, _, err := DeployFromOvf(ctx, c.Client, f, spec); err != nil {
		t.Fatalf("first deploy: %v", err)
	}
	_, created, err := DeployFromOvf(ctx, c.Client, f, spec)
	if err != nil {
		t.Fatalf("second deploy: %v", err)
	}
	if created {
		t.Fatal("second deploy created another VM; not idempotent")
	}
	_ = c
}

func TestDeployFromOvfAdoptsAnUnownedVM(t *testing.T) {
	c, f := startVCSimWithFolder(t)
	ctx := context.Background()
	descriptor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(minimalOVF))
	}))
	t.Cleanup(descriptor.Close)

	spec := OVFSpec{
		Name: "esxi-template", OVFURL: descriptor.URL + "/esxi.ovf",
		Folder: "vm/nested", Datacenter: "DC0", Cluster: "DC0_C0",
		Owner:        "ci-op-abc-1",
		Lease:        "lease-1",
		JobNamespace: "ci-op-abc123",
	}
	// The crash window is a VM that exists with no owner annotation: deploy with
	// no Owner first, then retry with one, as the interrupted run would have been
	// retried after it set the annotations in its spec.
	naked := spec
	naked.Owner = ""
	naked.Lease = ""
	naked.JobNamespace = ""
	if _, _, err := DeployFromOvf(ctx, c.Client, f, naked); err != nil {
		t.Fatalf("first deploy: %v", err)
	}

	adopted, created, err := DeployFromOvf(ctx, c.Client, f, spec)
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
}

func TestDeployFromOvfRequiresAName(t *testing.T) {
	c, f := startVCSimWithFolder(t)
	if _, _, err := DeployFromOvf(context.Background(), c.Client, f, OVFSpec{}); err == nil {
		t.Fatal("DeployFromOvf accepted an empty spec")
	}
}

// The descriptor is the only network access in this path, so a failure to fetch
// it must be reported as such.
func TestDeployFromOvfReportsADescriptorFailure(t *testing.T) {
	c, f := startVCSimWithFolder(t)
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	dead.Close()

	_, _, err := DeployFromOvf(context.Background(), c.Client, f, OVFSpec{
		Name: "t", OVFURL: dead.URL + "/x.ovf", Folder: "vm/nested", Datacenter: "DC0",
	})
	if err == nil {
		t.Fatal("DeployFromOvf succeeded with an unreachable descriptor")
	}
}

// The finder a caller has is shared with every other reconcile, so it must not be
// pinned here: this deploy needs a finder of its own, pinned to the spec's
// datacenter. An unpinned one also cannot look a VM up by name at all ("please
// specify a datacenter"), which is what the old code fed its idempotency check.
func TestDeployFromOvfUsesItsOwnFinder(t *testing.T) {
	c, _ := startVCSimWithFolder(t)
	ctx := context.Background()
	descriptor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(minimalOVF))
	}))
	t.Cleanup(descriptor.Close)

	unpinned := find.NewFinder(c.Client, false)
	if _, err := unpinned.VirtualMachine(ctx, "anything"); err == nil {
		t.Fatal("the finder started out pinned, so the test proves nothing")
	}

	spec := OVFSpec{
		Name: "esxi-template", OVFURL: descriptor.URL + "/esxi.ovf",
		Folder: "vm/nested", Datacenter: "DC0", Cluster: "DC0_C0",
	}
	vmObj, created, err := DeployFromOvf(ctx, c.Client, unpinned, spec)
	if err != nil {
		t.Fatalf("DeployFromOvf with an unpinned finder: %v", err)
	}
	if !created || vmObj == nil || vmObj.Name() != spec.Name {
		t.Fatalf("deployed %v (created=%v), want %q", vmObj, created, spec.Name)
	}

	// A pinned finder resolves a cluster by bare name; an unpinned one cannot.
	if _, err := unpinned.ClusterComputeResource(ctx, "DC0_C0"); err == nil {
		t.Fatal("DeployFromOvf pinned the caller's finder")
	}
}

// A remote download occupies /tmp until its temp file is removed after the import,
// and the appliance is 8.4GB against a 30GiB emptyDir: the number of downloads
// that hold a temp file at once has to be bounded, not just the number running.
func TestFetchArchiveBoundsConcurrentDownloads(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(minimalOVF))
	}))
	t.Cleanup(server.Close)
	spec := OVFSpec{Name: "esxi-template", OVFURL: server.URL + "/esxi.ova"}

	const callers = 4
	var (
		mu    sync.Mutex
		held  int
		peak  int
		paths []string
		errs  []error
	)
	release := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			path, cleanup, err := fetchArchive(context.Background(), spec)
			if err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
				return
			}
			mu.Lock()
			held++
			peak = max(peak, held)
			paths = append(paths, path)
			mu.Unlock()
			<-release
			cleanup()
			mu.Lock()
			held--
			mu.Unlock()
		}()
	}

	// Wait for the bound to be reached, then leave the waiters long enough to get
	// past it if the semaphore were not there.
	deadline := time.Now().Add(10 * time.Second)
	for {
		mu.Lock()
		got := held
		mu.Unlock()
		if got == cap(ovfDownloadSem) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d downloads hold a temp file, want %d", got, cap(ovfDownloadSem))
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	mu.Lock()
	got := peak
	mu.Unlock()
	if got != maxConcurrentOVFDownloads {
		t.Errorf("peak concurrent downloads = %d, want %d", got, maxConcurrentOVFDownloads)
	}

	close(release)
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	if len(errs) > 0 {
		t.Fatalf("fetchArchive: %v", errs[0])
	}
	if peak > cap(ovfDownloadSem) {
		t.Errorf("peak concurrent downloads = %d, want at most %d", peak, cap(ovfDownloadSem))
	}
	for _, path := range paths {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("temp file %q survived its cleanup: %v", path, err)
		}
	}
}

// A reconcile that is cancelled must not sit waiting for someone else's slot: the
// whole wait is bounded by the context, not by the import ahead of it.
func TestFetchArchiveGivesUpWaitingForASlotWhenCancelled(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(minimalOVF))
	}))
	t.Cleanup(server.Close)
	spec := OVFSpec{Name: "esxi-template", OVFURL: server.URL + "/esxi.ova"}

	for i := 0; i < cap(ovfDownloadSem); i++ {
		_, cleanup, err := fetchArchive(context.Background(), spec)
		if err != nil {
			t.Fatalf("fill slot %d: %v", i, err)
		}
		defer cleanup()
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	_, _, err := fetchArchive(ctx, spec)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("fetchArchive with a cancelled context = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("waiting for a slot took %s after the context was cancelled", elapsed)
	}
}

var _ = vimtypes.VirtualMachineConfigSpec{}

// The VCSA marks almost every guestinfo.* as userConfigurable=false, and vSphere
// rejects those in the OVF property mapping; they have to be written to the vApp
// config instead. The ESXi appliance declares all of its own, so they stay in the
// mapping.
func TestOVFPropertiesSplitsByUserConfigurable(t *testing.T) {
	yes, no := true, false
	envelope := &ovf.Envelope{
		VirtualSystem: &ovf.VirtualSystem{
			Product: []ovf.ProductSection{{
				Property: []ovf.Property{
					{Key: "guestinfo.password", UserConfigurable: &yes},
					{Key: "guestinfo.cis.appliance.root.shell", UserConfigurable: &no},
					{Key: "guestinfo.cis.appliance.ssh.enabled", UserConfigurable: &no},
				},
			}},
		},
	}
	mapping, vapp, err := ovfProperties(envelope, map[string]string{
		"guestinfo.password":                  "secret",
		"guestinfo.cis.appliance.root.shell":  "True",
		"guestinfo.cis.appliance.ssh.enabled": "True",
	})
	if err != nil {
		t.Fatalf("ovfProperties: %v", err)
	}
	if len(mapping) != 1 || mapping[0].Key != "guestinfo.password" || mapping[0].Value != "secret" {
		t.Errorf("mapping = %+v, want only guestinfo.password", mapping)
	}
	if len(vapp) != 2 {
		t.Errorf("vApp properties = %v, want the two not-user-configurable ones", vapp)
	}
	if vapp["guestinfo.cis.appliance.root.shell"] != "True" {
		t.Errorf("vApp properties lost the shell value: %v", vapp)
	}

	// A property the appliance does not declare cannot go in the OVF mapping either
	// (the import rejects it); it is left to the vApp edit, which skips what the VM
	// does not have. Failing here would break a deploy over one vendor property.
	undeclared, vappUndeclared, err := ovfProperties(envelope, map[string]string{"guestinfo.typo": "x"})
	if err != nil {
		t.Fatalf("ovfProperties: %v", err)
	}
	if len(undeclared) != 0 {
		t.Errorf("mapping = %+v, want none for an undeclared property", undeclared)
	}
	if vappUndeclared["guestinfo.typo"] != "x" {
		t.Errorf("undeclared property did not reach the vApp edit: %v", vappUndeclared)
	}
}
