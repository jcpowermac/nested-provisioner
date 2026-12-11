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
	"crypto/tls"
	"strings"
	"testing"

	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/simulator"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/jcpowermac/nested-provisioner/api/v1alpha1"
	"github.com/jcpowermac/nested-provisioner/internal/controller"
	"github.com/jcpowermac/nested-provisioner/internal/platform"
	"github.com/jcpowermac/nested-provisioner/internal/vsphere"
	"github.com/jcpowermac/nested-provisioner/internal/vsphere/vm"
)

// startReclaimVCSim brings up one hosting vCenter with the vm/nested folder, which
// is where the vms phase clones to, and returns its URL plus a finder pinned to
// DC0.
func startReclaimVCSim(t *testing.T) (string, *find.Finder) {
	t.Helper()
	m := simulator.VPX()
	m.Datacenter = 1
	m.Cluster = 1
	m.Host = 1
	m.Machine = 1 // one VM to use as the clone source
	if err := m.Create(); err != nil {
		t.Fatalf("vcsim model: %v", err)
	}
	// HTTPS, because Reclaim builds its URL from a credential key, which is a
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
	dc, err := f.Datacenter(context.Background(), "DC0")
	if err != nil {
		t.Fatalf("datacenter: %v", err)
	}
	folders, err := dc.Folders(context.Background())
	if err != nil {
		t.Fatalf("folders: %v", err)
	}
	if _, err := folders.VmFolder.CreateFolder(context.Background(), platform.FolderName); err != nil {
		t.Fatalf("create vm folder: %v", err)
	}
	return srv.URL.String(), f
}

// cloneVM puts one VM in DC0/vm/nested the way the vms phase does. An empty owner
// is written as no annotation at all, which is what a VM this operator never
// claimed looks like.
func cloneVM(t *testing.T, f *find.Finder, name, owner string) {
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

// legacyEnv is a NestedEnvironment created under the previous schema: a Lease, no
// deploymentTarget. Its teardown has no placement to look anything up in.
func legacyEnv() *v1alpha1.NestedEnvironment {
	return &v1alpha1.NestedEnvironment{
		ObjectMeta: metav1.ObjectMeta{
			Name: "np-test-1", Namespace: "vsphere-infra-helpers",
			Labels: map[string]string{controller.JobNamespaceLabel: "ci-op-abc123"},
		},
		Spec: v1alpha1.NestedEnvironmentSpec{
			CredentialsSecret: corev1.LocalObjectReference{Name: "nested-vcenter"},
			Lease:             v1alpha1.LeaseReference{Name: "nested-lease", Namespace: "vsphere-infra-helpers"},
		},
	}
}

// reclaimProvisioner is the real provisioner over vcsim, with the credential
// Secret keyed by the vCenter's own name — how the hosting vCenter is discovered.
func reclaimProvisioner(t *testing.T, server string) *VSphereProvisioner {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("scheme: %v", err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("scheme: %v", err)
	}
	key := vsphere.CredentialKey(server)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "nested-vcenter", Namespace: "vsphere-infra-helpers"},
		Data: map[string][]byte{
			key + ".username": []byte("user"),
			key + ".password": []byte("pass"),
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(secret).Build()
	cache := vsphere.NewCache(vsphere.CacheOptions{})
	t.Cleanup(func() { cache.Close(context.Background()) })
	return NewVSphereProvisioner(c, cache)
}

// A CR from before spec.deploymentTarget existed must still reclaim its VMs: they
// are found through the hosting vCenter the Secret names, by the names status
// recorded, and only the ones whose owner annotation is this environment go.
func TestReclaimDestroysTheVMsOfATargetlessEnvironment(t *testing.T) {
	server, f := startReclaimVCSim(t)
	for _, name := range []string{"np-test-1-1", "np-test-1-2", "np-test-1-vcenter"} {
		cloneVM(t, f, name, "np-test-1")
	}
	cloneVM(t, f, "np-test-2-1", "np-test-2")

	e := legacyEnv()
	e.Status.Objects = []v1alpha1.ObservedObject{
		{Kind: "VirtualMachine", Name: "np-test-1-1"},
		{Kind: "VirtualMachine", Name: "np-test-1-2"},
		{Kind: "VirtualMachine", Name: "np-test-1-vcenter"},
	}

	scope := &controller.DeleteScope{Environment: e.Name, OwnerLabel: controller.OwnerLabel}
	if err := New(reclaimProvisioner(t, server), 1).Delete(context.Background(), e, scope); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	for _, name := range []string{"np-test-1-1", "np-test-1-2", "np-test-1-vcenter"} {
		if vmExists(t, f, name) {
			t.Errorf("%q survived the teardown of a targetless environment", name)
		}
	}
	if !vmExists(t, f, "np-test-2-1") {
		t.Error("a VM belonging to another environment was destroyed")
	}
}

// The name is the caller's, not proof: a VM called "<env>-N" with no owner
// annotation may belong to another job, so it is refused and named in the
// remainder instead of deleted (design §8). What the pass can prove is still gone
// afterwards, because one refusal must not stop the reclaim.
func TestReclaimRefusesAVMWithNoOwnerAnnotation(t *testing.T) {
	server, f := startReclaimVCSim(t)
	cloneVM(t, f, "np-test-1-1", "np-test-1")
	cloneVM(t, f, "np-test-1-2", "")

	e := legacyEnv() // status.objects is empty, so the "<env>-*" names are the candidates

	scope := &controller.DeleteScope{Environment: e.Name, OwnerLabel: controller.OwnerLabel}
	err := New(reclaimProvisioner(t, server), 1).Delete(context.Background(), e, scope)
	if err == nil {
		t.Fatal("Delete did not report the VM it refused")
	}
	if !strings.Contains(err.Error(), "np-test-1-2") {
		t.Errorf("remainder %q does not name the VM it refused", err)
	}
	if !vmExists(t, f, "np-test-1-2") {
		t.Error("an unannotated VM was destroyed")
	}
	if vmExists(t, f, "np-test-1-1") {
		t.Error("a refusal stopped the reclaim of the VM the pass could prove was ours")
	}
}
