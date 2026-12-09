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
			Lease:             v1alpha1.LeaseReference{Name: "lease-1"},
			CredentialsSecret: corev1.LocalObjectReference{Name: "nested-vcenter"},
			Media: v1alpha1.MediaSpec{
				ESXi:    v1alpha1.OVFSource{OVFURL: "http://ova.example.com/esxi.ova", Version: "7.0u3q"},
				VCenter: v1alpha1.OVFSource{OVFURL: "http://ova.example.com/vcsa.ova", Version: "8.0u2c"},
			},
			HostsPerFailureDomain: i32(2),
			DatastoreSharing:      "Shared",
			TimeoutSeconds:        i32(5400),
			FailureDomains: []v1alpha1.FailureDomain{
				{Name: "zone-1", Networks: []string{"VM Network"}},
				{Name: "zone-2", Networks: []string{"VM Network", "secondary"}},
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
	// 2 failure domains x 2 hosts, numbered cumulatively from the environment name.
	want := []string{"ci-op-abc-12345-1", "ci-op-abc-12345-2", "ci-op-abc-12345-3", "ci-op-abc-12345-4"}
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
	if got, want := byFD["zone-2"][0], "ci-op-abc-12345-3"; got != want {
		t.Errorf("zone-2 first host = %q, want %q", got, want)
	}
	// Order must follow the spec's failureDomains order, not map iteration.
	if top.Hosts[0] != byFD["zone-1"][0] || top.Hosts[1] != byFD["zone-1"][1] {
		t.Errorf("host order does not follow the spec: %v", top.Hosts)
	}
}

func TestDeriveDefaultsHostsPerFailureDomainToOne(t *testing.T) {
	e := env()
	e.Spec.HostsPerFailureDomain = nil
	top, err := Derive(e)
	if err != nil {
		t.Fatalf("Derive: %v", err)
	}
	if got, want := len(top.Hosts), 2; got != want {
		t.Errorf("len(Hosts) = %d, want %d", got, want)
	}
}

func TestDeriveSingleFailureDomain(t *testing.T) {
	e := env()
	e.Spec.FailureDomains = e.Spec.FailureDomains[:1]
	e.Spec.HostsPerFailureDomain = nil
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
		{"duplicate failure domain names", func(e *v1alpha1.NestedEnvironment) { e.Spec.FailureDomains[1].Name = "zone-1" }, "duplicate"},
		{"missing esxi ovf", func(e *v1alpha1.NestedEnvironment) { e.Spec.Media.ESXi.OVFURL = "" }, "media.esxi.ovfURL"},
		{"missing vcenter ovf", func(e *v1alpha1.NestedEnvironment) { e.Spec.Media.VCenter.OVFURL = "" }, "media.vcenter.ovfURL"},
		{"esxi url is not http", func(e *v1alpha1.NestedEnvironment) { e.Spec.Media.ESXi.OVFURL = "file:///esxi.ova" }, "media.esxi.ovfURL"},
		{"esxi newer than vcenter", func(e *v1alpha1.NestedEnvironment) {
			e.Spec.Media.ESXi.Version = "8.0u2c"
			e.Spec.Media.VCenter.Version = "7.0u3q"
		}, "newer"},
		{"hosts per failure domain zero", func(e *v1alpha1.NestedEnvironment) { e.Spec.HostsPerFailureDomain = i32(0) }, "hostsPerFailureDomain"},
		{"timeout too small", func(e *v1alpha1.NestedEnvironment) { e.Spec.TimeoutSeconds = i32(5) }, "timeoutSeconds"},
		{"unknown datastore sharing", func(e *v1alpha1.NestedEnvironment) { e.Spec.DatastoreSharing = "Sometimes" }, "datastoreSharing"},
		{"missing lease name", func(e *v1alpha1.NestedEnvironment) { e.Spec.Lease.Name = "" }, "lease.name"},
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

func TestVersionMajor(t *testing.T) {
	cases := map[string]int{"7.0u3q": 7, "8.0u2c": 8, "9": 9, "": 0, "future": 0}
	for in, want := range cases {
		if got := versionMajor(in); got != want {
			t.Errorf("versionMajor(%q) = %d, want %d", in, got, want)
		}
	}
}
