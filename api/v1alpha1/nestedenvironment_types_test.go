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

package v1alpha1

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func strptr(s string) *string { return &s }
func i32ptr(i int32) *int32   { return &i }

// vCenterOptions keeps the fixture readable.
func v1alpha1VCenterOptions() VCenterOptions {
	return VCenterOptions{Domain: "vsphere.local", DeploymentOption: "tiny"}
}
func full() *NestedEnvironment {
	now := metav1.Now()
	return &NestedEnvironment{
		ObjectMeta: metav1.ObjectMeta{Name: "ns-abc", Namespace: "vsphere-infra-helpers"},
		Spec: NestedEnvironmentSpec{
			Lease:             LeaseReference{Name: "lease-1", Namespace: "vsphere-infra-helpers"},
			CredentialsSecret: corev1.LocalObjectReference{Name: "nested-vcenter"},
			DeploymentTarget: DeploymentTarget{
				Server: "vc.example.com", Datacenter: "DC0", ComputeCluster: "DC0_C0",
				Datastore: "LocalDS_0", Networks: []string{"DC0_DVPG0"},
			},
			Media: MediaSpec{
				ESXi:    OVFSource{OVFURL: "http://ova-host/ESXi.ova", Version: "7.0u3q"},
				VCenter: OVFSource{OVFURL: "http://ova-host/VCSA.ova", Version: "8.0u2c"},
			},
			VCenter:          v1alpha1VCenterOptions(),
			Sizing:           Sizing{CPUs: 8, MemoryMiB: 32768, DiskGiB: 120},
			DatastoreSharing: "Shared",
			TimeoutSeconds:   i32ptr(5400),
			Hosts: []Host{
				{Name: "ns-abc-1", FailureDomain: "zone-1"},
				{Name: "ns-abc-2", FailureDomain: "zone-1", Sizing: &Sizing{CPUs: 4, MemoryMiB: 8192, DiskGiB: 40}},
			},
			FailureDomains: []FailureDomain{
				{Name: "zone-1", Datacenter: "cidatacenter-nested-0", Cluster: "cicluster-nested-0", Networks: []string{"VM Network"}},
			},
		},
		Status: NestedEnvironmentStatus{
			ObservedGeneration: 1,
			LastSyncTime:       &now,
			Conditions: []metav1.Condition{{
				Type: ConditionReady, Status: metav1.ConditionTrue, Reason: ReasonProvisioned, Message: "ok",
			}},
			Objects: []ObservedObject{{
				Kind: "VirtualMachine", Name: "ns-abc-1", ManagedObjectID: "vm-123", Deadline: &now,
			}},
			VCenter:  &ObservedVCenter{Server: "s", Address: "1.2.3.4", CACert: "pem"},
			LeaseRef: &LeaseReference{Name: "lease-1", Namespace: "vsphere-infra-helpers"},
		},
	}
}

// The JSON contract is what CI and the installer read, so the tags are pinned
// here rather than left to the generator.
func TestJSONTags(t *testing.T) {
	b, err := json.Marshal(full())
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	got := string(b)

	for _, want := range []string{
		`"lease"`, `"credentialsSecret"`, `"media"`, `"esxi"`, `"vcenter"`, `"ovfURL"`,
		`"deploymentTarget"`, `"computeCluster"`, `"datastore"`,
		`"sizing"`, `"cpus"`, `"memoryMiB"`, `"diskGiB"`, `"hosts"`, `"failureDomain"`,
		`"datastoreSharing"`, `"timeoutSeconds"`,
		`"failureDomains"`, `"networks"`,
		`"lastSyncTime"`, `"managedObjectID"`, `"leaseRef"`, `"observedGeneration"`,
		`"objects"`, `"topology"`, `"address"`, `"domain"`, `"deploymentOption"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("marshalled object is missing %s", want)
		}
	}
	for _, unwanted := range []string{`"phase"`, `"vcenterVersion"`, `"vcenters"`, `"credentialsSecretRef"`, `"leaseExpiry"`, `"hostsPerFailureDomain"`} {
		if strings.Contains(got, unwanted) {
			t.Errorf("marshalled object still contains %s", unwanted)
		}
	}
}

func TestRoundTrip(t *testing.T) {
	in := full()
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out NestedEnvironment
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out.Spec.Media.VCenter.OVFURL != in.Spec.Media.VCenter.OVFURL {
		t.Errorf("media.vcenter.ovfURL lost in round trip: %q", out.Spec.Media.VCenter.OVFURL)
	}
	if len(out.Spec.Hosts) != 2 || out.Spec.Hosts[0].Name != in.Spec.Hosts[0].Name {
		t.Errorf("spec.hosts lost in round trip: %+v", out.Spec.Hosts)
	}
	if len(out.Status.Objects) != 1 || out.Status.Objects[0].ManagedObjectID != "vm-123" {
		t.Errorf("status.objects lost in round trip: %+v", out.Status.Objects)
	}
}

// A host without its own sizing inherits spec.sizing; one that has it wins.
// Both halves have to survive the JSON round trip, because that is the contract
// the controller reads and CI writes.
func TestHostSizingRoundTrip(t *testing.T) {
	tests := []struct {
		name string
		spec NestedEnvironmentSpec
		want map[string]Sizing // host name -> effective sizing
	}{
		{
			name: "host override wins over the shared sizing",
			spec: NestedEnvironmentSpec{
				Sizing: Sizing{CPUs: 8, MemoryMiB: 32768, DiskGiB: 120},
				Hosts: []Host{
					{Name: "host-1", FailureDomain: "zone-1"},
					{Name: "host-2", FailureDomain: "zone-2", Sizing: &Sizing{CPUs: 16, MemoryMiB: 65536, DiskGiB: 200}},
				},
			},
			want: map[string]Sizing{
				"host-1": {CPUs: 8, MemoryMiB: 32768, DiskGiB: 120},
				"host-2": {CPUs: 16, MemoryMiB: 65536, DiskGiB: 200},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b, err := json.Marshal(NestedEnvironment{Spec: tc.spec})
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			var out NestedEnvironment
			if err := json.Unmarshal(b, &out); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if out.Spec.Sizing != tc.spec.Sizing {
				t.Errorf("spec.sizing lost in round trip: %+v", out.Spec.Sizing)
			}
			if len(out.Spec.Hosts) != len(tc.want) {
				t.Fatalf("spec.hosts round tripped as %+v", out.Spec.Hosts)
			}
			for _, h := range out.Spec.Hosts {
				effective := out.Spec.Sizing
				if h.Sizing != nil {
					effective = *h.Sizing
				}
				if effective != tc.want[h.Name] {
					t.Errorf("host %s effective sizing is %+v, want %+v", h.Name, effective, tc.want[h.Name])
				}
			}
		})
	}
}

// M0's definition of done includes the generated CRD carrying the markers the
// design promises, so assert them against the artifact rather than the source.
func TestGeneratedCRDMarkers(t *testing.T) {
	b, err := os.ReadFile("../../config/crd/bases/nested.openshift.io_nestedenvironments.yaml")
	if err != nil {
		// The CRD is committed; a missing file means generation was skipped.
		t.Fatalf("generated CRD is missing (run make manifests): %v", err)
	}
	crd := string(b)
	for _, want := range []string{
		"self == oldSelf", // spec immutability
		"name: v1alpha1",  // served version
		"subresources:",   // status subresource
		"status: {}",      // status subresource body
		"shortNames:",     // oc get nestedenv
		"nestedenv",
		"additionalPrinterColumns:",   // Ready / Reason / Age
		"x-kubernetes-list-map-keys:", // conditions and objects
		"- kind",                      // status.objects is keyed by kind *and* name
		"- name",
		"- type", // conditions keyed by type
		"minimum: 1",
	} {
		if !strings.Contains(crd, want) {
			t.Errorf("generated CRD is missing %q", want)
		}
	}
}

func TestDeepCopyIsIndependent(t *testing.T) {
	in := full()
	out := in.DeepCopy()
	out.Spec.Media.ESXi.OVFURL = "changed"
	if in.Spec.Media.ESXi.OVFURL == "changed" {
		t.Fatal("DeepCopy shares the spec with the original")
	}
	out.Status.Objects[0].ManagedObjectID = "changed"
	if in.Status.Objects[0].ManagedObjectID == "changed" {
		t.Fatal("DeepCopy shares status.objects with the original")
	}
	out.Spec.DeploymentTarget.Networks[0] = "changed"
	if in.Spec.DeploymentTarget.Networks[0] == "changed" {
		t.Fatal("DeepCopy shares spec.deploymentTarget.networks with the original")
	}
}

func TestSharedDatastoreRoundTrips(t *testing.T) {
	// The one field that makes datastoreSharing: "Shared" mean something: the
	// NFS export every host mounts, named in the CR because nothing else knows
	// where it lives (design Appendix A row 16).
	env := &NestedEnvironment{}
	if err := json.Unmarshal([]byte(`{
		"spec": {
			"datastoreSharing": "Shared",
			"sharedDatastore": {
				"nfs": {
					"server": "fsf-dal1003h-fz.adn.networklayer.com",
					"path": "/DSW02SEV2284482_22/data01",
					"type": "nfs41",
					"access": "ReadWrite"
				}
			}
		}
	}`), env); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	nfs := env.Spec.SharedDatastore.NFS
	if nfs == nil {
		t.Fatal("sharedDatastore.nfs did not round-trip")
	}
	if nfs.Server != "fsf-dal1003h-fz.adn.networklayer.com" || nfs.Path != "/DSW02SEV2284482_22/data01" {
		t.Errorf("nfs = %+v", nfs)
	}
	if nfs.Type != "nfs41" {
		t.Errorf("type = %q, want nfs41", nfs.Type)
	}
	if nfs.Access != "ReadWrite" {
		t.Errorf("access = %q, want ReadWrite", nfs.Access)
	}

	out, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, want := range []string{`"sharedDatastore":{"nfs":{"server":"`, `"path":"/DSW02SEV2284482_22/data01"`, `"type":"nfs41"`, `"access":"ReadWrite"`} {
		if !strings.Contains(string(out), want) {
			t.Errorf("marshalled JSON lacks %s: %s", want, out)
		}
	}
}
