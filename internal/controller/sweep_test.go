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

package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/simulator"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/jcpowermac/nested-provisioner/api/v1alpha1"
	"github.com/jcpowermac/nested-provisioner/internal/platform"
	"github.com/jcpowermac/nested-provisioner/internal/vsphere"
	"github.com/jcpowermac/nested-provisioner/internal/vsphere/vm"
)

const sweepNamespace = "vsphere-infra-helpers"

// startSweepVCSim brings up one datacenter with the vm/nested folder and returns
// the server URL and a finder pinned to DC0.
func startSweepVCSim(t *testing.T) (string, *find.Finder) {
	t.Helper()
	m := simulator.VPX()
	m.Datacenter = 1
	m.Cluster = 1
	m.Host = 1
	m.Machine = 1 // one VM to use as the clone source
	if err := m.Create(); err != nil {
		t.Fatalf("vcsim model: %v", err)
	}
	srv := m.Service.NewServer()
	t.Cleanup(srv.Close)

	c, err := vsphere.New(context.Background(), vsphere.Config{
		URL: srv.URL.String(), Username: "user", Password: "pass", Insecure: true,
	})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { c.Logout(context.Background()) })
	f, err := c.FinderAt(context.Background(), "DC0")
	if err != nil {
		t.Fatalf("finder: %v", err)
	}
	dc, err := f.Datacenter(context.Background(), "DC0")
	if err != nil {
		t.Fatalf("datacenter: %v", err)
	}
	dcFolders, err := dc.Folders(context.Background())
	if err != nil {
		t.Fatalf("folders: %v", err)
	}
	// The vms phase creates this folder before cloning; here the test does.
	if _, err := dcFolders.VmFolder.CreateFolder(context.Background(), platform.FolderName); err != nil {
		t.Fatalf("create vm folder: %v", err)
	}
	return srv.URL.String(), f
}

// cloneNested puts one VM in DC0/vm/nested exactly as the vms phase does: owner
// and lease annotations from the environment. An empty lease is written as no
// lease annotation at all, which is what a VM created before the annotation
// existed looks like.
func cloneNested(t *testing.T, f *find.Finder, name, owner, lease string) {
	t.Helper()
	ctx := context.Background()
	templates, err := f.VirtualMachineList(ctx, "*")
	if err != nil || len(templates) == 0 {
		t.Fatalf("template VMs: %v (%d)", err, len(templates))
	}
	spec := vm.CloneSpec{
		Name:         name,
		TemplatePath: templates[0].Name(),
		Datacenter:   "DC0",
		Cluster:      "DC0_C0",
		Folder:       "vm/" + platform.FolderName,
		Owner:        owner,
		Lease:        lease,
	}
	if _, _, err := vm.CloneFromTemplate(ctx, f, spec); err != nil {
		t.Fatalf("clone %q: %v", name, err)
	}
}

func vmExists(t *testing.T, f *find.Finder, name string) bool {
	t.Helper()
	_, err := f.VirtualMachine(context.Background(), name)
	return err == nil
}

// leaseFor builds a fulfilled Lease. The sweep reads its placement to know which
// inventory to scan, so at least one Lease has to exist for a pass to look
// anywhere at all.
func leaseFor(name, server string) *unstructured.Unstructured {
	l := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "vspherecapacitymanager.splat.io/v1",
		"kind":       "Lease",
		"metadata":   map[string]any{"name": name, "namespace": sweepNamespace},
		"status": map[string]any{
			"server": server,
			"topology": map[string]any{
				"datacenter":     "/DC0",
				"computeCluster": "/DC0/host/DC0_C0",
			},
		},
	}}
	l.SetGroupVersionKind(vsphere.LeaseGVK)
	return l
}

func sweepSecret(server string) *corev1.Secret {
	key := vsphere.CredentialKey(server)
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "nested-vcenter", Namespace: sweepNamespace},
		Data: map[string][]byte{
			key + ".username": []byte("user"),
			key + ".password": []byte("pass"),
		},
	}
}

func newSweeper(t *testing.T, objs ...client.Object) (*Sweeper, *vsphere.Cache) {
	t.Helper()
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("scheme: %v", err)
	}
	if err := v1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("scheme: %v", err)
	}
	// The Lease is read as unstructured, so its GVKs have to be known to the
	// fake client for List to work.
	s.AddKnownTypeWithName(vsphere.LeaseGVK, &unstructured.Unstructured{})
	s.AddKnownTypeWithName(vsphere.LeaseGVK.GroupVersion().WithKind("LeaseList"), &unstructured.UnstructuredList{})

	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build()
	cache := vsphere.NewCache(vsphere.CacheOptions{})
	t.Cleanup(func() { cache.Close(context.Background()) })
	return &Sweeper{
		Client:     c,
		Cache:      cache,
		Namespace:  sweepNamespace,
		SecretName: "nested-vcenter",
		Interval:   0, // the tests drive sweepOnce directly
	}, cache
}

// (b) The VM names its lease, the environment is gone and so is that lease: the
// scope is provably free, so the VM is reclaimed.
func TestSweepDestroysTheVMsOfALeaseThatIsGone(t *testing.T) {
	server, f := startSweepVCSim(t)
	cloneNested(t, f, "ci-op-abc-1-1", "ci-op-abc", "released-lease")

	sweeper, _ := newSweeper(t, leaseFor("some-other-lease", server), sweepSecret(server))
	swept, err := sweeper.sweepOnce(context.Background())
	if err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	if len(swept.Unreachable) != 0 {
		t.Fatalf("unreachable: %v", swept.Unreachable)
	}
	if len(swept.Destroyed) != 1 || swept.Destroyed[0] != "ci-op-abc/ci-op-abc-1-1" {
		t.Fatalf("destroyed = %v, want [ci-op-abc/ci-op-abc-1-1]", swept.Destroyed)
	}
	if vmExists(t, f, "ci-op-abc-1-1") {
		t.Fatal("the orphaned VM is still in the inventory")
	}
}

// (a) The VM does not name a lease, so the pass cannot prove the scope is free,
// even with no environment and no lease of that name in sight. A VM created
// before the lease annotation existed looks exactly like this.
func TestSweepLeavesAVMThatNamesNoLease(t *testing.T) {
	server, f := startSweepVCSim(t)
	cloneNested(t, f, "ci-op-abc-1-1", "ci-op-abc", "")

	sweeper, _ := newSweeper(t, leaseFor("some-other-lease", server), sweepSecret(server))
	swept, err := sweeper.sweepOnce(context.Background())
	if err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	if len(swept.Destroyed) != 0 {
		t.Fatalf("swept a VM whose lease is unknown: %v", swept.Destroyed)
	}
	if len(swept.Skipped) != 1 || !strings.Contains(swept.Skipped[0], "does not name a lease") {
		t.Fatalf("skipped = %v, want one entry saying the VM names no lease", swept.Skipped)
	}
	if !vmExists(t, f, "ci-op-abc-1-1") {
		t.Fatal("a VM whose lease is unknown was destroyed")
	}
}

// (c) The VM names a lease that still exists: whatever the environment is
// called, the scope is held, so this is another job's live nested environment.
// Without this gate the sweep tears it down (design §14.6).
func TestSweepLeavesAVMWhoseLeaseExists(t *testing.T) {
	server, f := startSweepVCSim(t)
	cloneNested(t, f, "ci-op-abc-1-1", "ci-op-abc", "held-lease")

	sweeper, _ := newSweeper(t,
		leaseFor("some-other-lease", server),
		leaseFor("held-lease", server),
		sweepSecret(server))
	swept, err := sweeper.sweepOnce(context.Background())
	if err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	if len(swept.Destroyed) != 0 {
		t.Fatalf("swept a leased scope's VM: %v", swept.Destroyed)
	}
	if !vmExists(t, f, "ci-op-abc-1-1") {
		t.Fatal("a leased scope's VM was destroyed")
	}
}

// An owner whose VMs name different leases is not judged either: one of the two
// leases may still be held, and destroying half an environment is worse than
// leaving it for a human.
func TestSweepLeavesAVMWhoseVMsDisagreeOnTheLease(t *testing.T) {
	server, f := startSweepVCSim(t)
	cloneNested(t, f, "ci-op-abc-1-1", "ci-op-abc", "lease-one")
	cloneNested(t, f, "ci-op-abc-1-2", "ci-op-abc", "lease-two")

	sweeper, _ := newSweeper(t, leaseFor("some-other-lease", server), sweepSecret(server))
	swept, err := sweeper.sweepOnce(context.Background())
	if err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	if len(swept.Destroyed) != 0 {
		t.Fatalf("swept VMs whose leases disagree: %v", swept.Destroyed)
	}
	if len(swept.Skipped) != 1 || !strings.Contains(swept.Skipped[0], "different leases") {
		t.Fatalf("skipped = %v, want one entry saying the leases disagree", swept.Skipped)
	}
}

// The environment exists, so its VMs are not orphans however long its lease has
// been gone. Without this gate a sweep would tear down a converging environment
// between two reconciles.
func TestSweepLeavesTheVMsOfALiveEnvironment(t *testing.T) {
	server, f := startSweepVCSim(t)
	cloneNested(t, f, "ci-op-abc-1-1", "ci-op-abc", "released-lease")

	env := newEnv()
	env.Name = "ci-op-abc"
	env.Namespace = sweepNamespace
	env.Spec.Lease = v1alpha1.LeaseReference{Name: "released-lease"}

	sweeper, _ := newSweeper(t, leaseFor("some-other-lease", server), sweepSecret(server), env)
	swept, err := sweeper.sweepOnce(context.Background())
	if err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	if len(swept.Destroyed) != 0 {
		t.Fatalf("swept a live environment's VM: %v", swept.Destroyed)
	}
	if !vmExists(t, f, "ci-op-abc-1-1") {
		t.Fatal("a live environment's VM was destroyed")
	}
}

// (d) An unannotated VM is never ours to delete: nothing proves this operator
// made it, and design §8 forbids touching it even when the name looks like a
// leak.
func TestSweepNeverTouchesAnUnannotatedVM(t *testing.T) {
	server, f := startSweepVCSim(t)
	cloneNested(t, f, "not-ours-1", "", "")

	sweeper, _ := newSweeper(t, leaseFor("some-other-lease", server), sweepSecret(server))
	swept, err := sweeper.sweepOnce(context.Background())
	if err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	if len(swept.Destroyed) != 0 {
		t.Fatalf("swept an unannotated VM: %v", swept.Destroyed)
	}
	if !vmExists(t, f, "not-ours-1") {
		t.Fatal("an unannotated VM was destroyed")
	}
}

// A VM with a lease annotation but no owner is not ours either: the leaf the
// owner gate protects. Without it the VM would be swept as an owner named "".
func TestSweepNeverTouchesAVMWithoutAnOwnerAnnotation(t *testing.T) {
	server, f := startSweepVCSim(t)
	cloneNested(t, f, "nobody-1", "", "released-lease")

	sweeper, _ := newSweeper(t, leaseFor("some-other-lease", server), sweepSecret(server))
	swept, err := sweeper.sweepOnce(context.Background())
	if err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	if len(swept.Destroyed) != 0 {
		t.Fatalf("swept a VM with no owner annotation: %v", swept.Destroyed)
	}
	if !vmExists(t, f, "nobody-1") {
		t.Fatal("a VM with no owner annotation was destroyed")
	}
}

// A pass that cannot enumerate the namespace must destroy nothing: neither gate
// can be decided, and guessing is the failure §14.6 is about.
func TestSweepDestroysNothingWhenTheGatesCannotBeRead(t *testing.T) {
	server, f := startSweepVCSim(t)
	cloneNested(t, f, "ci-op-abc-1-1", "ci-op-abc", "released-lease")

	// No Secret: the pass cannot connect at all.
	sweeper, _ := newSweeper(t, leaseFor("some-other-lease", server))
	if _, err := sweeper.sweepOnce(context.Background()); err == nil {
		t.Fatal("a missing credentials Secret was not an error")
	}
	if !vmExists(t, f, "ci-op-abc-1-1") {
		t.Fatal("a VM was destroyed without a readable credentials Secret")
	}
}

// Start is a no-op when the sweep is disabled or the namespace is unknown.
func TestSweepStartIsOffWithoutAnIntervalOrNamespace(t *testing.T) {
	for _, tc := range []struct {
		name    string
		sweeper *Sweeper
	}{
		{"no interval", &Sweeper{Interval: 0, Namespace: sweepNamespace}},
		{"no namespace", &Sweeper{Interval: time.Minute, Namespace: ""}},
	} {
		if err := tc.sweeper.Start(context.Background()); err != nil {
			t.Errorf("%s: Start = %v, want nil", tc.name, err)
		}
	}
}

// A blank owner annotation is not an owner: it is left alone as well.
func TestSweepTreatsABlankAnnotationAsUnannotated(t *testing.T) {
	server, f := startSweepVCSim(t)
	cloneNested(t, f, "blank-1", " ", "released-lease")

	sweeper, _ := newSweeper(t, leaseFor("some-other-lease", server), sweepSecret(server))
	swept, err := sweeper.sweepOnce(context.Background())
	if err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	if len(swept.Destroyed) != 0 {
		t.Fatalf("swept a VM with a blank owner: %v", swept.Destroyed)
	}
}
