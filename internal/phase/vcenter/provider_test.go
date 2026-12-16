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
	"context"
	"errors"
	"testing"

	"github.com/jcpowermac/nested-provisioner/internal/vsphere"
)

// The bundle is what CI publishes as $SHARED_DIR/additional_ca_cert.pem, so the
// appliance is not Ready until it is in hand.
func TestObserveAPISetsTheCABundleAfterTheProbe(t *testing.T) {
	var fetchedFrom string
	p := &VSphereProvisioner{
		Prober: func(context.Context, string, vsphere.Config) error { return nil },
		CACertFetcher: func(_ context.Context, baseURL string) (string, error) {
			fetchedFrom = baseURL
			return "-----BEGIN CERTIFICATE-----\nCA\n-----END CERTIFICATE-----\n", nil
		},
	}

	got := p.observeAPI(context.Background(), Appliance{Name: "vc", Address: "10.0.0.9"}, vsphere.Config{})

	if !got.Ready {
		t.Fatal("Ready = false with the API answering and the bundle in hand")
	}
	if got.CACert == "" {
		t.Fatal("no CA certificate reported")
	}
	if fetchedFrom != "https://10.0.0.9:443" {
		t.Errorf("fetched the bundle from %q, want the appliance's HTTPS endpoint", fetchedFrom)
	}
}

// The appliance regenerates its certificate during first boot, so a read before
// the API answers publishes the pre-regeneration bundle.
func TestObserveAPIReadsNoBundleBeforeTheAPIAnswers(t *testing.T) {
	fetched := false
	p := &VSphereProvisioner{
		Prober: func(context.Context, string, vsphere.Config) error { return errors.New("connection refused") },
		CACertFetcher: func(context.Context, string) (string, error) {
			fetched = true
			return "PEM", nil
		},
	}

	got := p.observeAPI(context.Background(), Appliance{Name: "vc", Address: "10.0.0.9"}, vsphere.Config{})

	if fetched {
		t.Error("read the CA bundle before the authenticated API probe answered")
	}
	if got.Ready || got.CACert != "" {
		t.Errorf("appliance = %+v, want not ready and no certificate", got)
	}
}

// A failed fetch is a wait, not a fault: observeAPI reports it as not ready, and
// the phase requeues on that (TestReconcileRequeuesWhenTheCABundleFetchFailed).
func TestObserveAPITreatsAFailedFetchAsNotReady(t *testing.T) {
	p := &VSphereProvisioner{
		Prober:        func(context.Context, string, vsphere.Config) error { return nil },
		CACertFetcher: func(context.Context, string) (string, error) { return "", errors.New("status 500") },
	}

	got := p.observeAPI(context.Background(), Appliance{Name: "vc", Address: "10.0.0.9", PoweredOn: true}, vsphere.Config{})

	if got.Ready || got.CACert != "" {
		t.Errorf("appliance = %+v, want not ready and no certificate", got)
	}
	if !got.PoweredOn {
		t.Error("a failed fetch dropped what was already observed")
	}
}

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

// The appliance is configured with its own SSO domain (VAppProperties), so its
// admin account is administrator@<domain>. The Secret's username belongs to the
// *hosting* vCenter, which the appliance has never heard of.
func TestNestedConfigUsesTheAppliancesSSOAdminAccount(t *testing.T) {
	e, _ := env()
	hosting := vsphere.Config{Username: "ci-bot@corp.local", Password: "hunter2"}

	for _, tc := range []struct{ domain, want string }{
		{"", "administrator@vsphere.local"},
		{"custom.local", "administrator@custom.local"},
	} {
		e.Spec.VCenter.Domain = tc.domain
		got := nestedConfig(hosting, e)
		if got.Username != tc.want {
			t.Errorf("domain %q: Username = %q, want %q", tc.domain, got.Username, tc.want)
		}
		if got.Password != "hunter2" {
			t.Errorf("domain %q: Password = %q, want the Secret's", tc.domain, got.Password)
		}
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

// The appliance is deployed into the vCenter spec.deploymentTarget names, so its
// placement comes from there, not from the nested names in the spec.
func TestOVFSpecForUsesHostingPlacementFromTheDeploymentTarget(t *testing.T) {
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
		t.Errorf("placement = %s/%s, want the deployment target's", spec.Datacenter, spec.Cluster)
	}
	if spec.Datastore != "wldn-130-cl01-vsan01" {
		t.Errorf("Datastore = %q", spec.Datastore)
	}
	if len(spec.Networks) != 1 || spec.Networks[0] != "ci-vlan-981" {
		t.Errorf("Networks = %v, want the deployment target's portgroups", spec.Networks)
	}
	if spec.Properties["guestinfo.cis.vmdir.password"] != "hunter2" {
		t.Error("the appliance password did not come from the credential")
	}
}
