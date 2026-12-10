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

package vcenter

import (
	"testing"

	"github.com/jcpowermac/nested-provisioner/internal/vsphere"
)

// The appliance property set is what makes it configure itself on first boot;
// the Ansible set exactly these (vcnested.yml:61-100).
func TestVAppProperties(t *testing.T) {
	e, _ := env()
	props := VAppProperties(e, "hunter2")

	for key, want := range map[string]string{
		"guestinfo.cis.appliance.net.addr.family": "ipv4",
		"guestinfo.cis.appliance.net.mode":        "dhcp",
		"guestinfo.cis.appliance.root.passwd":     "hunter2",
		"guestinfo.cis.vmdir.password":            "hunter2",
		"guestinfo.cis.deployment.autoconfig":     "True",
		"guestinfo.cis.appliance.ssh.enabled":     "True",
		"domain":                                  "vsphere.local",
	} {
		if got, ok := props[key]; !ok || got != want {
			t.Errorf("property %q = %q (present=%v), want %q", key, got, ok, want)
		}
	}
}

func TestVAppPropertiesDefaultsTheDomain(t *testing.T) {
	e, _ := env()
	e.Spec.VCenter.Domain = ""
	if got := VAppProperties(e, "p")["domain"]; got != "vsphere.local" {
		t.Errorf("domain = %q, want vsphere.local", got)
	}
}

func TestDeploymentOptionDefaults(t *testing.T) {
	e, _ := env()
	if got := deploymentOption(e); got != "tiny" {
		t.Errorf("deploymentOption = %q, want tiny", got)
	}
	e.Spec.VCenter.DeploymentOption = "small"
	if got := deploymentOption(e); got != "small" {
		t.Errorf("deploymentOption = %q, want small", got)
	}
}

// The appliance attaches to one network: the lease deployment network.
func TestDeploymentNetworkIsTheFirst(t *testing.T) {
	_, top := env()
	got := deploymentNetwork(top)
	if len(got) != 1 || got[0] != "VM Network" {
		t.Fatalf("deploymentNetwork = %v, want [VM Network]", got)
	}
}

// The appliance is deployed into the leased vCenter, so its placement comes from
// the Lease, not from the nested names in the spec.
func TestOVFSpecForUsesHostingPlacementFromTheLease(t *testing.T) {
	e, top := env()
	target := vsphere.Target{
		Datacenter: "wldn-130-DC",
		Cluster:    "wldn-130-cl01",
		Datastore:  "wldn-130-cl01-vsan01",
		Networks:   []string{"ci-vlan-981"},
		Config:     vsphere.Config{Password: "hunter2"},
	}
	spec := OVFSpecFor(e, top, target, "nested-vcenter", "vm/nested")

	if spec.Datacenter != "wldn-130-DC" || spec.Cluster != "wldn-130-cl01" {
		t.Errorf("placement = %s/%s, want the lease's", spec.Datacenter, spec.Cluster)
	}
	if spec.Datastore != "wldn-130-cl01-vsan01" {
		t.Errorf("Datastore = %q", spec.Datastore)
	}
	if len(spec.Networks) != 1 || spec.Networks[0] != "ci-vlan-981" {
		t.Errorf("Networks = %v, want the lease's portgroups", spec.Networks)
	}
	if spec.Properties["guestinfo.cis.vmdir.password"] != "hunter2" {
		t.Error("the appliance password did not come from the credential")
	}
}
