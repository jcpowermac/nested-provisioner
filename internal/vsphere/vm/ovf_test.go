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
	"net/http"
	"net/http/httptest"
	"testing"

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
