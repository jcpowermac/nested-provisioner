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

package platform

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/jcpowermac/nested-provisioner/api/v1alpha1"
)

func i32(v int32) *int32 { return &v }

// env builds a valid NestedEnvironment; tests mutate what they care about.
func env() *v1alpha1.NestedEnvironment {
	return &v1alpha1.NestedEnvironment{
		ObjectMeta: metav1.ObjectMeta{Name: "ci-op-abc-12345", Namespace: "vsphere-infra-helpers"},
		Spec: v1alpha1.NestedEnvironmentSpec{
			CredentialsSecret: corev1.LocalObjectReference{Name: "nested-vcenter"},
			DeploymentTarget: v1alpha1.DeploymentTarget{
				Server: "vc", Datacenter: "wldn-130-DC", ComputeCluster: "wldn-130-cl01",
				Datastore: "wldn-130-cl01-vsan01", Networks: []string{"ci-vlan-981"},
			},
			Media: v1alpha1.MediaSpec{
				ESXi:    v1alpha1.OVFSource{OVFURL: "http://ova.example.com/esxi.ova", Version: "7.0u3q"},
				VCenter: v1alpha1.OVFSource{OVFURL: "http://ova.example.com/vcsa.ova", Version: "8.0u2c"},
			},
			Sizing:           v1alpha1.Sizing{CPUs: 8, MemoryMiB: 16384, DiskGiB: 1024},
			DatastoreSharing: "Shared",
			TimeoutSeconds:   i32(5400),
			FailureDomains: []v1alpha1.FailureDomain{
				{Name: "zone-1", Datacenter: "cidatacenter-nested-0", Cluster: "cicluster-nested-0", Networks: []string{"VM Network"}},
				{Name: "zone-2", Datacenter: "cidatacenter-nested-1", Cluster: "cicluster-nested-3", Networks: []string{"VM Network", "secondary"}},
			},
			// Interleaved on purpose: spec order is not failure-domain order, and
			// only esxi-a2 overrides the shared sizing.
			Hosts: []v1alpha1.Host{
				{Name: "esxi-a1", FailureDomain: "zone-1"},
				{Name: "esxi-b1", FailureDomain: "zone-2"},
				{Name: "esxi-a2", FailureDomain: "zone-1", Sizing: &v1alpha1.Sizing{CPUs: 4, MemoryMiB: 8192, DiskGiB: 1024}},
			},
		},
	}
}

func TestDeriveTwoFailureDomains(t *testing.T) {
	top, err := Derive(env())
	if err != nil {
		t.Fatalf("Derive: %v", err)
	}
	if got, want := len(top.Datacenters), 2; got != want {
		t.Fatalf("len(Datacenters) = %d, want %d (%v)", got, want, top.Datacenters)
	}
	if got, want := top.Datacenters[0], "cidatacenter-nested-0"; got != want {
		t.Errorf("Datacenters[0] = %q, want %q", got, want)
	}
	if got, want := top.Datacenters[1], "cidatacenter-nested-1"; got != want {
		t.Errorf("Datacenters[1] = %q, want %q", got, want)
	}
	if got, want := top.Clusters[0], "cicluster-nested-0"; got != want {
		t.Errorf("Clusters[0] = %q, want %q", got, want)
	}
	// Host names come from the CR, never derived from the environment name.
	want := []string{"esxi-a1", "esxi-b1", "esxi-a2"}
	if len(top.Hosts) != len(want) {
		t.Fatalf("Hosts = %v, want %v", top.Hosts, want)
	}
	for i := range want {
		if top.Hosts[i] != want[i] {
			t.Errorf("Hosts[%d] = %q, want %q", i, top.Hosts[i], want[i])
		}
	}
	// The vCenter VM is not an ESXi host and is named separately.
	if got, want := top.VCenterVM, "ci-op-abc-12345-vcenter"; got != want {
		t.Errorf("VCenterVM = %q, want %q", got, want)
	}
}

func TestDeriveHostsByFailureDomain(t *testing.T) {
	top, err := Derive(env())
	if err != nil {
		t.Fatalf("Derive: %v", err)
	}
	byFD := top.HostsByFailureDomain()
	if len(byFD) != 2 {
		t.Fatalf("HostsByFailureDomain() has %d keys, want 2: %v", len(byFD), byFD)
	}
	if got, want := len(byFD["zone-1"]), 2; got != want {
		t.Errorf("zone-1 hosts = %d, want %d", got, want)
	}
	if got, want := byFD["zone-2"][0], "esxi-b1"; got != want {
		t.Errorf("zone-2 first host = %q, want %q", got, want)
	}
	if got, want := byFD["zone-1"][1], "esxi-a2"; got != want {
		t.Errorf("zone-1 second host = %q, want %q", got, want)
	}
	if got, want := top.FailureDomainOf("esxi-a2"), "zone-1"; got != want {
		t.Errorf("FailureDomainOf(esxi-a2) = %q, want %q", got, want)
	}
}

// Hosts is spec.hosts order: interleaving across failure domains must survive.
func TestDeriveHostsFollowCROrder(t *testing.T) {
	top, err := Derive(env())
	if err != nil {
		t.Fatalf("Derive: %v", err)
	}
	want := []string{"esxi-a1", "esxi-b1", "esxi-a2"}
	if strings.Join(top.Hosts, ",") != strings.Join(want, ",") {
		t.Fatalf("Hosts = %v, want %v", top.Hosts, want)
	}
}

// Two hosts in one failure domain may differ: the host's own sizing wins, the
// shared sizing applies to the host without one.
func TestSizingForHostOverrideElseShared(t *testing.T) {
	top, err := Derive(env())
	if err != nil {
		t.Fatalf("Derive: %v", err)
	}
	shared := v1alpha1.Sizing{CPUs: 8, MemoryMiB: 16384, DiskGiB: 1024}
	override := v1alpha1.Sizing{CPUs: 4, MemoryMiB: 8192, DiskGiB: 1024}
	for host, want := range map[string]v1alpha1.Sizing{"esxi-a1": shared, "esxi-b1": shared, "esxi-a2": override} {
		if got := top.SizingFor(host); got != want {
			t.Errorf("SizingFor(%q) = %+v, want %+v", host, got, want)
		}
	}
}

func TestDeriveSingleFailureDomain(t *testing.T) {
	e := env()
	e.Spec.FailureDomains = e.Spec.FailureDomains[:1]
	e.Spec.Hosts = e.Spec.Hosts[:1]
	top, err := Derive(e)
	if err != nil {
		t.Fatalf("Derive: %v", err)
	}
	if got, want := len(top.Hosts), 1; got != want {
		t.Errorf("len(Hosts) = %d, want %d", got, want)
	}
	if got, want := len(top.Datacenters), 1; got != want {
		t.Errorf("len(Datacenters) = %d, want %d", got, want)
	}
}

func TestDeriveNetworksAreOrderedAndDeduplicated(t *testing.T) {
	top, err := Derive(env())
	if err != nil {
		t.Fatalf("Derive: %v", err)
	}
	// "VM Network" appears in both failure domains and must appear once.
	if got, want := strings.Join(top.Networks, ","), "VM Network,secondary"; got != want {
		t.Errorf("Networks = %q, want %q", got, want)
	}
}

func TestDeriveIsDeterministic(t *testing.T) {
	first, err := Derive(env())
	if err != nil {
		t.Fatalf("Derive: %v", err)
	}
	for i := 0; i < 20; i++ {
		next, err := Derive(env())
		if err != nil {
			t.Fatalf("Derive: %v", err)
		}
		if strings.Join(next.Hosts, ",") != strings.Join(first.Hosts, ",") {
			t.Fatalf("Derive is not deterministic: %v vs %v", next.Hosts, first.Hosts)
		}
	}
}

func TestDeriveRejectsInvalidSpec(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*v1alpha1.NestedEnvironment)
		want   string
	}{
		{"no failure domains", func(e *v1alpha1.NestedEnvironment) { e.Spec.FailureDomains = nil }, "failureDomains"},
		{"failure domain without name", func(e *v1alpha1.NestedEnvironment) { e.Spec.FailureDomains[0].Name = "" }, "name"},
		{"failure domain without networks", func(e *v1alpha1.NestedEnvironment) { e.Spec.FailureDomains[0].Networks = nil }, "networks"},
		{"failure domain without datacenter", func(e *v1alpha1.NestedEnvironment) { e.Spec.FailureDomains[0].Datacenter = "" }, "datacenter"},
		{"failure domain without cluster", func(e *v1alpha1.NestedEnvironment) { e.Spec.FailureDomains[0].Cluster = "" }, "cluster"},
		{"duplicate failure domain names", func(e *v1alpha1.NestedEnvironment) { e.Spec.FailureDomains[1].Name = "zone-1" }, "duplicate"},
		{"missing esxi ovf", func(e *v1alpha1.NestedEnvironment) { e.Spec.Media.ESXi.OVFURL = "" }, "media.esxi.ovfURL"},
		{"missing vcenter ovf", func(e *v1alpha1.NestedEnvironment) { e.Spec.Media.VCenter.OVFURL = "" }, "media.vcenter.ovfURL"},
		{"esxi url is not http", func(e *v1alpha1.NestedEnvironment) { e.Spec.Media.ESXi.OVFURL = "file:///esxi.ova" }, "media.esxi.ovfURL"},
		{"esxi newer than vcenter", func(e *v1alpha1.NestedEnvironment) {
			e.Spec.Media.ESXi.Version = "8.0u2c"
			e.Spec.Media.VCenter.Version = "7.0u3q"
		}, "newer"},
		{"no hosts", func(e *v1alpha1.NestedEnvironment) { e.Spec.Hosts = nil }, "hosts: at least one host is required"},
		{"host name is not a DNS label", func(e *v1alpha1.NestedEnvironment) { e.Spec.Hosts[0].Name = "zone-1/esxi" }, `hosts[0].name "zone-1/esxi" is not a DNS-1123 label`},
		{"duplicate host names", func(e *v1alpha1.NestedEnvironment) { e.Spec.Hosts[1].Name = "esxi-a1" }, `hosts[1].name "esxi-a1" is a duplicate`},
		// vms.go skips <environment>-vcenter when it lists hosts, so a host with
		// that name would be reported and never provisioned.
		{"host named like the nested vCenter", func(e *v1alpha1.NestedEnvironment) {
			e.Spec.Hosts[0].Name = e.Name + VCenterVMSuffix
		}, "is also the nested vCenter VM's name"},
		{"host names an undeclared failure domain", func(e *v1alpha1.NestedEnvironment) { e.Spec.Hosts[1].FailureDomain = "zone-9" }, `hosts[1].failureDomain "zone-9" is not one of failureDomains`},
		{"declared failure domain has no hosts", func(e *v1alpha1.NestedEnvironment) { e.Spec.Hosts = e.Spec.Hosts[:1] }, `failureDomains[1].name "zone-2" has no hosts`},
		{"shared sizing with no cpus", func(e *v1alpha1.NestedEnvironment) { e.Spec.Sizing.CPUs = 0 }, `hosts[0] "esxi-a1": effective sizing.cpus must be positive, got 0`},
		{"host override with no memory", func(e *v1alpha1.NestedEnvironment) {
			e.Spec.Hosts[2].Sizing = &v1alpha1.Sizing{CPUs: 4, MemoryMiB: 0, DiskGiB: 1024}
		}, `hosts[2] "esxi-a2": effective sizing.memoryMiB must be positive, got 0`},
		{"host override with no disk", func(e *v1alpha1.NestedEnvironment) {
			e.Spec.Hosts[2].Sizing = &v1alpha1.Sizing{CPUs: 4, MemoryMiB: 8192, DiskGiB: 0}
		}, `hosts[2] "esxi-a2": effective sizing.diskGiB must be positive, got 0`},
		{"timeout too small", func(e *v1alpha1.NestedEnvironment) { e.Spec.TimeoutSeconds = i32(5) }, "timeoutSeconds"},
		{"unknown datastore sharing", func(e *v1alpha1.NestedEnvironment) { e.Spec.DatastoreSharing = "Sometimes" }, "datastoreSharing"},
		{"missing server", func(e *v1alpha1.NestedEnvironment) { e.Spec.DeploymentTarget.Server = "" }, "deploymentTarget.server"},
		{"missing datacenter", func(e *v1alpha1.NestedEnvironment) { e.Spec.DeploymentTarget.Datacenter = "" }, "deploymentTarget.datacenter"},
		{"missing compute cluster", func(e *v1alpha1.NestedEnvironment) { e.Spec.DeploymentTarget.ComputeCluster = "" }, "deploymentTarget.computeCluster"},
		{"missing datastore", func(e *v1alpha1.NestedEnvironment) { e.Spec.DeploymentTarget.Datastore = "" }, "deploymentTarget.datastore"},
		{"no networks", func(e *v1alpha1.NestedEnvironment) { e.Spec.DeploymentTarget.Networks = nil }, "deploymentTarget.networks"},
		{"missing credentials secret", func(e *v1alpha1.NestedEnvironment) { e.Spec.CredentialsSecret.Name = "" }, "credentialsSecret"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := env()
			tc.mutate(e)
			_, err := Derive(e)
			if err == nil {
				t.Fatalf("Derive accepted an invalid spec")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not mention %q", err, tc.want)
			}
		})
	}
}

func TestDeriveAllowsUnknownVersions(t *testing.T) {
	// Versions are advisory: a new vSphere build must not need a code change.
	e := env()
	e.Spec.Media.ESXi.Version = "9.9future"
	e.Spec.Media.VCenter.Version = "9.9future"
	if _, err := Derive(e); err != nil {
		t.Fatalf("Derive rejected unknown versions: %v", err)
	}
}

func TestDeriveAllowsMixedVersions(t *testing.T) {
	// ESXi older than vCenter is a supported combination.
	e := env()
	e.Spec.Media.ESXi.Version = "7.0u3q"
	e.Spec.Media.VCenter.Version = "8.0u2c"
	if _, err := Derive(e); err != nil {
		t.Fatalf("Derive rejected ESXi 7 with vCenter 8: %v", err)
	}
}

func TestVersionParsing(t *testing.T) {
	cases := []struct {
		in           string
		major, minor int
		patch        int
		known        bool
	}{
		{"7.0u3q", 7, 0, 3, true},
		{"8.0u2c", 8, 0, 2, true},
		{"7.0.3.01400-22617221", 7, 0, 3, true},
		{"8.0.2.00100-22617221", 8, 0, 2, true},
		{"9", 9, 0, 0, true},
		{"", 0, 0, 0, false},
		{"future", 0, 0, 0, false},
	}
	for _, tc := range cases {
		got := version(tc.in)
		if got.known != tc.known || got.major != tc.major || got.minor != tc.minor || got.patch != tc.patch {
			t.Errorf("version(%q) = %+v, want {%d %d %d known=%v}", tc.in, got, tc.major, tc.minor, tc.patch, tc.known)
		}
	}
}

// A newer patch of an older major must not pass as "older": compare all parts.
func TestVersionComparison(t *testing.T) {
	if version("8.0u3").newerThan(version("8.0u2c")) != true {
		t.Error("8.0u3 should be newer than 8.0u2c")
	}
	if version("7.0u3q").newerThan(version("8.0u2c")) {
		t.Error("7.0u3q must not be newer than 8.0u2c")
	}
	if version("").newerThan(version("8.0.2")) || version("8.0.2").newerThan(version("")) {
		t.Error("unknown versions must not be comparable")
	}
}

// Production host-groups specs point several failure domains at one datacenter
// and one cluster (ipi-conf-vsphere-nested-host-groups-commands.py). The derived
// topology must not invent a datacenter or cluster per failure domain.
func TestDeriveSharedDatacenterAndCluster(t *testing.T) {
	e := env()
	e.Spec.FailureDomains = []v1alpha1.FailureDomain{
		{Name: "zone-1", Datacenter: "cidatacenter-nested-0", Cluster: "cicluster-nested-0", Networks: []string{"VM Network"}},
		{Name: "zone-2", Datacenter: "cidatacenter-nested-0", Cluster: "cicluster-nested-0", Networks: []string{"VM Network"}},
	}
	e.Spec.Hosts = []v1alpha1.Host{
		{Name: "esxi-a1", FailureDomain: "zone-1"},
		{Name: "esxi-b1", FailureDomain: "zone-2"},
	}
	top, err := Derive(e)
	if err != nil {
		t.Fatalf("Derive: %v", err)
	}
	if len(top.Datacenters) != 1 || top.Datacenters[0] != "cidatacenter-nested-0" {
		t.Fatalf("Datacenters = %v, want exactly cidatacenter-nested-0", top.Datacenters)
	}
	if len(top.Clusters) != 2 {
		t.Fatalf("Clusters should stay per failure domain, got %v", top.Clusters)
	}
	if unique := top.UniqueClusters(); len(unique) != 1 || unique[0] != "cicluster-nested-0" {
		t.Fatalf("UniqueClusters = %v, want exactly cicluster-nested-0", unique)
	}
	// The two failure domains still produce distinct hosts, in one cluster.
	if len(top.Hosts) != 2 {
		t.Fatalf("Hosts = %v, want 2", top.Hosts)
	}
	if got := top.HostsByFailureDomain()["zone-2"][0]; got != "esxi-b1" {
		t.Errorf("zone-2 host = %q, want esxi-b1", got)
	}
}

// Clusters are index aligned with failure domains, and each must be its own.
func TestDeriveClustersPerFailureDomain(t *testing.T) {
	top, err := Derive(env())
	if err != nil {
		t.Fatalf("Derive: %v", err)
	}
	if len(top.Clusters) != 2 || top.Clusters[0] != "cicluster-nested-0" || top.Clusters[1] != "cicluster-nested-3" {
		t.Fatalf("Clusters = %v, want [cicluster-nested-0 cicluster-nested-3]", top.Clusters)
	}
}
