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
	"crypto/tls"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/simulator"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/jcpowermac/nested-provisioner/api/v1alpha1"
	"github.com/jcpowermac/nested-provisioner/internal/platform"
	"github.com/jcpowermac/nested-provisioner/internal/vsphere"
	"github.com/jcpowermac/nested-provisioner/internal/vsphere/vm"
)

const sweepNamespace = "vsphere-infra-helpers"

// jobNamespace is the ci-op namespace the fixtures' VMs record. It exists in the
// cluster only when a test says so: its absence is the second sweep gate.
const jobNamespace = "ci-op-abc123"

// startSweepVCSim brings up one datacenter with the vm/nested folder and returns
// the server URL and a finder pinned to DC0.
func startSweepVCSim(t *testing.T) (string, *find.Finder) {
	t.Helper()
	return startSweepVCSimWithDatacenters(t, 1)
}

// startSweepVCSimWithDatacenters is the same model with more than one datacenter,
// so a test can leave some of them without a nested folder.
func startSweepVCSimWithDatacenters(t *testing.T, datacenters int32) (string, *find.Finder) {
	t.Helper()
	m := simulator.VPX()
	m.Datacenter = int(datacenters)
	m.Cluster = 1
	m.Host = 1
	m.Machine = 1 // one VM to use as the clone source
	if err := m.Create(); err != nil {
		t.Fatalf("vcsim model: %v", err)
	}
	// HTTPS, because the sweep builds its URL from a credential key, which is a
	// bare host:port and therefore always https — exactly as production is.
	m.Service.TLS = &tls.Config{}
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
	// The vms phase creates this folder before cloning; here the test does, in DC0
	// only, so every other datacenter looks like inventory never touched.
	dc, err := f.Datacenter(context.Background(), "DC0")
	if err != nil {
		t.Fatalf("datacenter: %v", err)
	}
	dcFolders, err := dc.Folders(context.Background())
	if err != nil {
		t.Fatalf("folders: %v", err)
	}
	if _, err := dcFolders.VmFolder.CreateFolder(context.Background(), platform.FolderName); err != nil {
		t.Fatalf("create vm folder: %v", err)
	}
	return srv.URL.String(), f
}

// cloneNested puts one VM in DC0/vm/nested exactly as the vms phase does: owner,
// lease and job-namespace annotations from the environment. An empty value is
// written as no annotation at all, which is what a VM created before that
// annotation existed looks like.
func cloneNested(t *testing.T, f *find.Finder, name, owner, lease, namespace string) {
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
		JobNamespace: namespace,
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

// sweepSecret holds one credential pair per vCenter, which is also how the sweep
// learns which vCenters to scan.
func sweepSecret(servers ...string) *corev1.Secret {
	data := map[string][]byte{}
	for _, server := range servers {
		key := vsphere.CredentialKey(server)
		data[key+".username"] = []byte("user")
		data[key+".password"] = []byte("pass")
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "nested-vcenter", Namespace: sweepNamespace},
		Data:       data,
	}
}

// liveJobNamespace is the Namespace object for a job that is still running. The
// sweep holds `get` on namespaces (deploy.yaml's ClusterRole), so the fake client
// must hold the object for the ordinary cases to test the gate and not a failure.
func liveJobNamespace() *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: jobNamespace}}
}

func newSweeper(t *testing.T, objs ...client.Object) (*Sweeper, *vsphere.Cache) {
	t.Helper()
	sweeper, cache, _ := newSweeperWith(t, nil, objs...)
	return sweeper, cache
}

func newSweeperWith(t *testing.T, funcs *interceptor.Funcs, objs ...client.Object) (*Sweeper, *vsphere.Cache, client.Client) {
	t.Helper()
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("scheme: %v", err)
	}
	if err := v1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("scheme: %v", err)
	}
	b := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...)
	if funcs != nil {
		b = b.WithInterceptorFuncs(*funcs)
	}
	c := b.Build()
	cache := vsphere.NewCache(vsphere.CacheOptions{})
	t.Cleanup(func() { cache.Close(context.Background()) })
	return &Sweeper{
		Client:     c,
		Cache:      cache,
		Namespace:  sweepNamespace,
		SecretName: "nested-vcenter",
		Interval:   0, // the tests drive sweepOnce directly
	}, cache, c
}

// (b) The VM records its job namespace, the environment is gone and so is that
// namespace: both gates pass, so the VM is reclaimed.
func TestSweepDestroysAVMWhoseJobNamespaceIsGone(t *testing.T) {
	server, f := startSweepVCSim(t)
	cloneNested(t, f, "ci-op-abc-1-1", "ci-op-abc", "released-lease", jobNamespace)

	sweeper, _ := newSweeper(t, sweepSecret(server))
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

// (b) The job namespace still exists: the CR may be gone, but the job that owns
// the nested environment is not, so this is an environment in use. Without this
// gate the sweep tears down a running installer (design §14.6).
func TestSweepLeavesAVMWhoseJobNamespaceExists(t *testing.T) {
	server, f := startSweepVCSim(t)
	cloneNested(t, f, "ci-op-abc-1-1", "ci-op-abc", "released-lease", jobNamespace)

	sweeper, _ := newSweeper(t, sweepSecret(server), liveJobNamespace())
	swept, err := sweeper.sweepOnce(context.Background())
	if err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	if len(swept.Destroyed) != 0 {
		t.Fatalf("swept a live job namespace's VM: %v", swept.Destroyed)
	}
	if len(swept.Unreachable) != 0 {
		t.Fatalf("unreachable: %v", swept.Unreachable)
	}
	if !vmExists(t, f, "ci-op-abc-1-1") {
		t.Fatal("a live job namespace's VM was destroyed")
	}
}

// A VM that records no job namespace leaves the second gate unproven, so it is
// skipped with a reason. A VM created before the annotation existed looks like
// this, and it is never swept.
func TestSweepLeavesAVMThatRecordsNoJobNamespace(t *testing.T) {
	server, f := startSweepVCSim(t)
	cloneNested(t, f, "ci-op-abc-1-1", "ci-op-abc", "released-lease", "")

	sweeper, _ := newSweeper(t, sweepSecret(server))
	swept, err := sweeper.sweepOnce(context.Background())
	if err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	if len(swept.Destroyed) != 0 {
		t.Fatalf("swept a VM whose job namespace is unknown: %v", swept.Destroyed)
	}
	if len(swept.Skipped) != 1 || !strings.Contains(swept.Skipped[0], "does not record a job namespace") {
		t.Fatalf("skipped = %v, want one entry saying the VM records no job namespace", swept.Skipped)
	}
	if !vmExists(t, f, "ci-op-abc-1-1") {
		t.Fatal("a VM whose job namespace is unknown was destroyed")
	}
}

// An owner whose VMs record different job namespaces is not judged either: one of
// the two namespaces may still exist, and destroying half an environment is worse
// than leaving it for a human.
func TestSweepLeavesAnOwnerWhoseVMsDisagreeOnTheJobNamespace(t *testing.T) {
	server, f := startSweepVCSim(t)
	cloneNested(t, f, "ci-op-abc-1-1", "ci-op-abc", "released-lease", "ci-op-one")
	cloneNested(t, f, "ci-op-abc-1-2", "ci-op-abc", "released-lease", "ci-op-two")

	sweeper, _ := newSweeper(t, sweepSecret(server))
	swept, err := sweeper.sweepOnce(context.Background())
	if err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	if len(swept.Destroyed) != 0 {
		t.Fatalf("swept VMs whose job namespaces disagree: %v", swept.Destroyed)
	}
	if len(swept.Skipped) != 1 || !strings.Contains(swept.Skipped[0], "different job namespaces") {
		t.Fatalf("skipped = %v, want one entry saying the namespaces disagree", swept.Skipped)
	}
}

// (a) The environment exists, so its VMs are not orphans. Without this gate a
// sweep would tear down a converging environment between two reconciles.
func TestSweepLeavesTheVMsOfALiveEnvironment(t *testing.T) {
	server, f := startSweepVCSim(t)
	cloneNested(t, f, "ci-op-abc-1-1", "ci-op-abc", "released-lease", jobNamespace)

	env := newEnv()
	env.Name = "ci-op-abc"
	env.Namespace = sweepNamespace

	sweeper, _ := newSweeper(t, sweepSecret(server), env)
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

// An unannotated VM is never ours to delete: nothing proves this operator made
// it, and design §8 forbids touching it even when the name looks like a leak.
func TestSweepNeverTouchesAnUnannotatedVM(t *testing.T) {
	server, f := startSweepVCSim(t)
	cloneNested(t, f, "not-ours-1", "", "", "")

	sweeper, _ := newSweeper(t, sweepSecret(server))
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

// A leaf gate: a VM with the other annotations but no owner is not ours either.
// Without it the VM would be swept as an owner named "".
func TestSweepNeverTouchesAVMWithoutAnOwnerAnnotation(t *testing.T) {
	server, f := startSweepVCSim(t)
	cloneNested(t, f, "nobody-1", "", "released-lease", jobNamespace)

	sweeper, _ := newSweeper(t, sweepSecret(server))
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

// A blank owner annotation is not an owner: it is left alone as well.
func TestSweepTreatsABlankAnnotationAsUnannotated(t *testing.T) {
	server, f := startSweepVCSim(t)
	cloneNested(t, f, "blank-1", " ", "released-lease", jobNamespace)

	sweeper, _ := newSweeper(t, sweepSecret(server))
	swept, err := sweeper.sweepOnce(context.Background())
	if err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	if len(swept.Destroyed) != 0 {
		t.Fatalf("swept a VM with a blank owner: %v", swept.Destroyed)
	}
}

// Two vCenters, credentials for both, one unreachable: half the inventory cannot
// be read, so nothing is destroyed and the other vCenter is named. Sweeping the
// readable half would destroy an environment whose siblings live on the other.
func TestSweepDestroysNothingWhenOneVCenterIsUnreachable(t *testing.T) {
	server, f := startSweepVCSim(t)
	cloneNested(t, f, "ci-op-abc-1-1", "ci-op-abc", "released-lease", jobNamespace)

	const unreachable = "vcenter-999.invalid"
	sweeper, _ := newSweeper(t, sweepSecret(server, unreachable))
	swept, err := sweeper.sweepOnce(context.Background())
	if err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	if len(swept.Destroyed) != 0 {
		t.Fatalf("destroyed %v with an unscannable vCenter in the pass", swept.Destroyed)
	}
	if len(swept.Unreachable) != 1 || !strings.Contains(swept.Unreachable[0], unreachable) {
		t.Fatalf("unreachable = %v, want one entry naming %s", swept.Unreachable, unreachable)
	}
	if !vmExists(t, f, "ci-op-abc-1-1") {
		t.Fatal("a VM was destroyed while part of the inventory was unscannable")
	}
}

// A datacenter this operator never cloned into has no nested folder. That is the
// common case for inventory it has not touched, so it is skipped quietly and the
// rest of the pass still runs.
func TestSweepSkipsADatacenterWithoutANestedFolder(t *testing.T) {
	server, f := startSweepVCSimWithDatacenters(t, 2)
	cloneNested(t, f, "ci-op-abc-1-1", "ci-op-abc", "released-lease", jobNamespace)

	sweeper, _ := newSweeper(t, sweepSecret(server))
	swept, err := sweeper.sweepOnce(context.Background())
	if err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	if len(swept.Unreachable) != 0 {
		t.Fatalf("a datacenter with no nested folder was reported: %v", swept.Unreachable)
	}
	if len(swept.Destroyed) != 1 {
		t.Fatalf("destroyed = %v, want the one orphan in DC0", swept.Destroyed)
	}
}

// A namespace the sweep cannot read is an open question, not an absent one: the
// pass destroys nothing. This is what a missing ClusterRole looks like, and it
// must never read as a healthy pass.
func TestSweepDestroysNothingWhenTheJobNamespaceCannotBeRead(t *testing.T) {
	server, f := startSweepVCSim(t)
	cloneNested(t, f, "ci-op-abc-1-1", "ci-op-abc", "released-lease", jobNamespace)

	forbidden := interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*corev1.Namespace); ok {
			return apierrors.NewForbidden(schema.GroupResource{Resource: "namespaces"}, key.Name, fmt.Errorf("no permission"))
		}
		return c.Get(ctx, key, obj, opts...)
	}}
	sweeper, _, _ := newSweeperWith(t, &forbidden, sweepSecret(server))
	swept, err := sweeper.sweepOnce(context.Background())
	if err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	if len(swept.Destroyed) != 0 {
		t.Fatalf("destroyed %v without being able to read the job namespace", swept.Destroyed)
	}
	if len(swept.Unreachable) != 1 || !strings.Contains(swept.Unreachable[0], jobNamespace) {
		t.Fatalf("unreachable = %v, want one entry naming %s", swept.Unreachable, jobNamespace)
	}
	if !vmExists(t, f, "ci-op-abc-1-1") {
		t.Fatal("a VM was destroyed without being able to read the job namespace")
	}
}

// A pass that cannot read the credentials Secret destroys nothing: neither gate
// can be decided, and guessing is the failure §14.6 is about.
func TestSweepDestroysNothingWithoutACredentialsSecret(t *testing.T) {
	server, f := startSweepVCSim(t)
	cloneNested(t, f, "ci-op-abc-1-1", "ci-op-abc", "released-lease", jobNamespace)

	sweeper, _ := newSweeper(t)
	if _, err := sweeper.sweepOnce(context.Background()); err == nil {
		t.Fatal("a missing credentials Secret was not an error")
	}
	if !vmExists(t, f, "ci-op-abc-1-1") {
		t.Fatal("a VM was destroyed without a readable credentials Secret")
	}
	if server == "" {
		t.Fatal("the vcsim server URL is empty")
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

// The Secret's key set is the sweep's inventory: a vCenter it does not name is
// never scanned, even when it holds an orphan of ours.
func TestSweepScansOnlyWhatTheSecretNames(t *testing.T) {
	_, unnamed := startSweepVCSim(t)
	cloneNested(t, unnamed, "ci-op-abc-1-1", "ci-op-abc", "released-lease", jobNamespace)
	named, _ := startSweepVCSim(t)

	sweeper, _ := newSweeper(t, sweepSecret(named))
	swept, err := sweeper.sweepOnce(context.Background())
	if err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	if len(swept.Destroyed) != 0 || len(swept.Unreachable) != 0 {
		t.Fatalf("swept %v / unreachable %v for a vCenter the Secret does not name", swept.Destroyed, swept.Unreachable)
	}
	if !vmExists(t, unnamed, "ci-op-abc-1-1") {
		t.Fatal("a VM on an unnamed vCenter was destroyed")
	}
}

// A password key with no matching username names no vCenter the pass can scan:
// serversIn reports it instead of dropping it, so the gap is logged rather than
// silent.
func TestServersInReportsAPasswordWithoutAUsername(t *testing.T) {
	secret := &corev1.Secret{Data: map[string][]byte{
		"vc-a.username": []byte("user"),
		"vc-a.password": []byte("pass"),
		"vc-b.password": []byte("pass"),
	}}

	servers, orphaned := serversIn(secret)
	if len(servers) != 1 || servers[0] != "vc-a" {
		t.Errorf("servers = %v, want [vc-a]", servers)
	}
	if len(orphaned) != 1 || orphaned[0] != "vc-b.password" {
		t.Errorf("orphaned = %v, want [vc-b.password]", orphaned)
	}
}
