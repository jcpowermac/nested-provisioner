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

package vms

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/vmware/govmomi/find"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/jcpowermac/nested-provisioner/api/v1alpha1"
	"github.com/jcpowermac/nested-provisioner/internal/platform"
	"github.com/jcpowermac/nested-provisioner/internal/vsphere"
)

func leaseObject(vcpus, memoryGiB int64, server string) *unstructured.Unstructured {
	l := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "vspherecapacitymanager.splat.io/v1",
		"kind":       "Lease",
		"metadata":   map[string]any{"name": "lease-1", "namespace": "vsphere-infra-helpers"},
		"spec":       map[string]any{"vcpus": vcpus, "memory": memoryGiB},
		"status":     map[string]any{},
	}}
	l.SetGroupVersionKind(LeaseGVK)
	l.SetName("lease-1")
	l.SetNamespace("vsphere-infra-helpers")
	if server != "" {
		_ = unstructured.SetNestedField(l.Object, server, "status", "server")
	}
	return l
}

// secretObject is the cloud-provider shape: one credential pair per vCenter,
// keyed by the name the lease reports, for every server these fixtures name.
func secretObject(user, password string) *corev1.Secret {
	data := map[string][]byte{}
	for _, server := range []string{"127.0.0.1:1", "https://vc/sdk", "pending", "vc", "pool-vc"} {
		key := vsphere.CredentialKey(server)
		data[key+".username"] = []byte(user)
		data[key+".password"] = []byte(password)
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "nested-vcenter", Namespace: "vsphere-infra-helpers"},
		Data:       data,
	}
}

func providerWith(t *testing.T, objs ...runtime.Object) (*VSphereProvisioner, *v1alpha1.NestedEnvironment, *platform.Topology) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("scheme: %v", err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("scheme: %v", err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objs...).Build()
	e, top := env()
	return NewVSphereProvisioner(c, nil), e, top
}

// The Ansible clones "<ova basename>-<cluster basename>" (esxinested.yml:37), so
// the template name must include the cluster or the clone finds nothing.
func TestTemplateName(t *testing.T) {
	cases := []struct {
		ovf, cluster, want string
	}{
		{"http://ova-host/Nested_ESXi7.0u3q_Appliance_Template_v1.ova", "cicluster-nested-0", "Nested_ESXi7.0u3q_Appliance_Template_v1-cicluster-nested-0"},
		{"http://ova-host/template.ovf", "DC0_C0", "template-DC0_C0"},
		{"http://ova-host/template.ova", "/cidatacenter-nested-0/host/cicluster-nested-3", "template-cicluster-nested-3"},
		{"http://ova-host/template.ova", "", "template"},
	}
	for _, tc := range cases {
		if got := TemplateName(tc.ovf, tc.cluster); got != tc.want {
			t.Errorf("TemplateName(%q,%q) = %q, want %q", tc.ovf, tc.cluster, got, tc.want)
		}
	}
}

// An unfulfilled lease is transient, not a failure: the step would otherwise
// fail a job whose lease simply had not been allocated yet.
func TestEndpointReportsAPendingLeaseAsTransient(t *testing.T) {
	p, e, _ := providerWith(t, leaseObject(1, 1, "pending"), secretObject("u", "p"))
	_, err := p.endpoint(context.Background(), e)
	if !errors.Is(err, ErrLeasePending) {
		t.Fatalf("endpoint error = %v, want ErrLeasePending", err)
	}
}

// A datastore pinned by the lease is used for the clone, as the Ansible does.
func TestDatastoreComesFromTheLease(t *testing.T) {
	lease := leaseObject(1, 1, "https://vc/sdk")
	if err := unstructured.SetNestedField(lease.Object, "/DC0/datastore/dsnested", "status", "topology", "datastore"); err != nil {
		t.Fatalf("set datastore: %v", err)
	}
	p, e, _ := providerWith(t, lease, secretObject("u", "p"))
	ds, err := p.datastore(context.Background(), e)
	if err != nil {
		t.Fatalf("datastore: %v", err)
	}
	if ds != "dsnested" {
		t.Errorf("datastore = %q, want dsnested", ds)
	}
}

// The Lease no longer sizes anything, but it is still required: it decides
// placement, so a missing one is an error rather than a default.
func TestTargetReportsAMissingLease(t *testing.T) {
	p, e, _ := providerWith(t)
	if _, err := p.target(context.Background(), e); err == nil {
		t.Fatal("target succeeded without a lease")
	}
}

func TestEndpointFallsBackToPoolInfo(t *testing.T) {
	lease := leaseObject(1, 1, "")
	if err := unstructured.SetNestedSlice(lease.Object, []any{
		map[string]any{"server": "https://pool-vc/sdk"},
	}, "status", "poolInfo"); err != nil {
		t.Fatalf("set poolInfo: %v", err)
	}
	p, e, _ := providerWith(t, lease, secretObject("u", "p"))

	got, err := p.endpoint(context.Background(), e)
	if err != nil {
		t.Fatalf("endpoint: %v", err)
	}
	if got != "https://pool-vc/sdk" {
		t.Errorf("endpoint = %q, want the first pool's server", got)
	}
}

func TestEndpointReportsALeaseWithoutAServer(t *testing.T) {
	p, e, _ := providerWith(t, leaseObject(1, 1, ""), secretObject("u", "p"))
	if _, err := p.endpoint(context.Background(), e); err == nil {
		t.Fatal("endpoint succeeded for a lease with no server")
	}
}

func TestCredentialsRequiresBothKeys(t *testing.T) {
	p, e, _ := providerWith(t, secretObject("administrator@vsphere.local", ""), leaseObject(1, 1, "https://vc/sdk"))
	if _, _, err := p.credentials(context.Background(), e); err == nil {
		t.Fatal("credentials accepted a secret without a password")
	}

	p2, e2, _ := providerWith(t, secretObject("administrator@vsphere.local", "hunter2"), leaseObject(1, 1, "https://vc/sdk"))
	user, password, err := p2.credentials(context.Background(), e2)
	if err != nil || user != "administrator@vsphere.local" || password != "hunter2" {
		t.Fatalf("credentials = %q/%q err=%v", user, password, err)
	}
}

func TestEnsureHostNeedsAConnection(t *testing.T) {
	p, e, top := providerWith(t, leaseObject(28, 112, "https://vc/sdk"), secretObject("u", "p"))
	// No cache configured: the phase must fail with a clear message rather than
	// panic, and the controller turns it into Degraded.
	if _, err := p.EnsureHost(context.Background(), e, top, top.Hosts[0]); err == nil {
		t.Fatal("EnsureHost succeeded without a vCenter cache")
	}
}

// Only a finder not-found means "gone". A transient vCenter failure must not be
// mistaken for it, or teardown releases the finalizer while the VM still exists.
func TestVMIsNotFoundDistinguishesFailures(t *testing.T) {
	if vmIsNotFound(errors.New("connection refused")) {
		t.Error("a transport failure was treated as a missing VM")
	}
	if !vmIsNotFound(&find.NotFoundError{}) {
		t.Error("a finder not-found was not recognised")
	}
}

// The hosts are cloned into the *leased* vCenter, so their placement comes from
// the Lease. The datacenter and cluster in the spec are the ones this operator
// creates inside the nested vCenter, which does not exist yet at clone time; using
// those names here asks the hosting vCenter for something that is not there.
func TestCloneSpecForUsesHostingPlacementFromTheLease(t *testing.T) {
	e, top := env()
	e.Spec.FailureDomains[0].Datacenter = "cidatacenter-nested-0"
	e.Spec.FailureDomains[0].Cluster = "cicluster-nested-0"

	target := vsphere.Target{
		Datacenter: "wldn-130-DC",
		Cluster:    "wldn-130-cl01",
		Datastore:  "wldn-130-cl01-vsan01",
		Networks:   []string{"ci-vlan-981"},
	}
	spec, err := CloneSpecFor(e, top, target, top.Hosts[0], "vm/nested")
	if err != nil {
		t.Fatalf("CloneSpecFor: %v", err)
	}
	if spec.Datacenter != "wldn-130-DC" {
		t.Errorf("Datacenter = %q, want the lease's datacenter", spec.Datacenter)
	}
	if spec.Cluster != "wldn-130-cl01" {
		t.Errorf("Cluster = %q, want the lease's cluster", spec.Cluster)
	}
	if spec.Datastore != "wldn-130-cl01-vsan01" {
		t.Errorf("Datastore = %q, want the lease's datastore", spec.Datastore)
	}
	if len(spec.Networks) != 1 || spec.Networks[0] != "ci-vlan-981" {
		t.Errorf("Networks = %v, want the lease's portgroups", spec.Networks)
	}
	// The template lives beside the leased cluster, so its name carries that
	// cluster, not the nested one.
	if !strings.Contains(spec.TemplatePath, "wldn-130-cl01") {
		t.Errorf("TemplatePath = %q, want the leased cluster in the name", spec.TemplatePath)
	}
	for _, nested := range []string{"cidatacenter-nested-0", "cicluster-nested-0"} {
		if strings.Contains(spec.Datacenter, nested) || strings.Contains(spec.Cluster, nested) || strings.Contains(spec.TemplatePath, nested) {
			t.Errorf("the nested placement %q leaked into the hosting clone", nested)
		}
	}
}

// Each host is cloned at its own sizing from the CR: an override on one host
// must not be averaged with, or leak into, its siblings in the same failure
// domain. The Lease decides placement only.
func TestCloneSpecForUsesEachHostsSizing(t *testing.T) {
	e, _ := env()
	e.Spec.Hosts[1].Sizing = &v1alpha1.Sizing{CPUs: 16, MemoryMiB: 65536, DiskGiB: 2048}
	top, err := platform.Derive(e)
	if err != nil {
		t.Fatalf("Derive: %v", err)
	}

	target := vsphere.Target{Datacenter: "wldn-130-DC", Cluster: "wldn-130-cl01"}
	want := []struct {
		cpus      int32
		memoryMiB int64
		diskBytes int64
	}{
		{8, 16384, 1024 << 30},  // spec.sizing
		{16, 65536, 2048 << 30}, // spec.hosts[1].sizing
	}
	for i, w := range want {
		spec, err := CloneSpecFor(e, top, target, top.Hosts[i], "vm/nested")
		if err != nil {
			t.Fatalf("CloneSpecFor(%s): %v", top.Hosts[i], err)
		}
		if spec.CPUs != w.cpus || spec.MemoryMiB != w.memoryMiB || spec.DiskBytes != w.diskBytes {
			t.Errorf("%s cloned at %d vCPU/%d MiB/%d bytes, want %d/%d/%d",
				top.Hosts[i], spec.CPUs, spec.MemoryMiB, spec.DiskBytes, w.cpus, w.memoryMiB, w.diskBytes)
		}
		if spec.CoresPerSocket != w.cpus {
			t.Errorf("%s CoresPerSocket = %d, want %d", top.Hosts[i], spec.CoresPerSocket, w.cpus)
		}
	}
}

func TestCloneSpecForRequiresALeasePlacement(t *testing.T) {
	e, top := env()
	if _, err := CloneSpecFor(e, top, vsphere.Target{Cluster: "c"}, top.Hosts[0], "vm/nested"); err == nil {
		t.Error("CloneSpecFor accepted a lease with no datacenter")
	}
	if _, err := CloneSpecFor(e, top, vsphere.Target{Datacenter: "d"}, top.Hosts[0], "vm/nested"); err == nil {
		t.Error("CloneSpecFor accepted a lease with no cluster")
	}
}

// serverOf is the vCenter the lease names, which is the key the credential secret
// uses for that vCenter's pair.
func serverOf(t *testing.T, lease *unstructured.Unstructured) string {
	t.Helper()
	server, _, _ := unstructured.NestedString(lease.Object, "status", "server")
	if server == "" {
		t.Fatal("the lease fixture names no server")
	}
	return server
}
