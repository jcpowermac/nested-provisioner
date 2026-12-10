package vcenter

import "testing"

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
