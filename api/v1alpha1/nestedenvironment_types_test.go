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
			Media: MediaSpec{
				ESXi:    OVFSource{OVFURL: "http://ova-host/ESXi.ova", Version: "7.0u3q"},
				VCenter: OVFSource{OVFURL: "http://ova-host/VCSA.ova", Version: "8.0u2c"},
			},
			VCenter:               v1alpha1VCenterOptions(),
			HostsPerFailureDomain: i32ptr(2),
			DatastoreSharing:      "Shared",
			TimeoutSeconds:        i32ptr(5400),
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
			VCenter:     &ObservedVCenter{Server: "s", Address: "1.2.3.4", CACert: "pem"},
			LeaseExpiry: &now,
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
		`"hostsPerFailureDomain"`, `"datastoreSharing"`, `"timeoutSeconds"`,
		`"failureDomains"`, `"networks"`,
		`"lastSyncTime"`, `"managedObjectID"`, `"leaseExpiry"`, `"observedGeneration"`,
		`"objects"`, `"topology"`, `"address"`, `"domain"`, `"deploymentOption"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("marshalled object is missing %s", want)
		}
	}
	for _, unwanted := range []string{`"phase"`, `"vcenterVersion"`, `"vcenters"`, `"credentialsSecretRef"`, `"leaseRef"`} {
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
	if out.Spec.HostsPerFailureDomain == nil || *out.Spec.HostsPerFailureDomain != 2 {
		t.Errorf("hostsPerFailureDomain lost in round trip")
	}
	if len(out.Status.Objects) != 1 || out.Status.Objects[0].ManagedObjectID != "vm-123" {
		t.Errorf("status.objects lost in round trip: %+v", out.Status.Objects)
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
}
