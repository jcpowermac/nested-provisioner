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

package fabric

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	neturl "net/url"
	"reflect"
	"testing"

	"github.com/vmware/govmomi/simulator"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/jcpowermac/nested-provisioner/api/v1alpha1"
	"github.com/jcpowermac/nested-provisioner/internal/controller"
	"github.com/jcpowermac/nested-provisioner/internal/platform"
	"github.com/jcpowermac/nested-provisioner/internal/vsphere"
	"github.com/jcpowermac/nested-provisioner/internal/vsphere/ensure"
)

func env() (*v1alpha1.NestedEnvironment, *platform.Topology) {
	e := &v1alpha1.NestedEnvironment{
		ObjectMeta: metav1.ObjectMeta{Name: "ci-op-abc-1", Namespace: "vsphere-infra-helpers"},
		Spec: v1alpha1.NestedEnvironmentSpec{
			CredentialsSecret: corev1.LocalObjectReference{Name: "nested-vcenter"},
			DeploymentTarget: v1alpha1.DeploymentTarget{
				Server: "vc", Datacenter: "wldn-130-DC", ComputeCluster: "wldn-130-cl01",
				Datastore: "wldn-130-cl01-vsan01", Networks: []string{"ci-vlan-981"},
			},
			Media: v1alpha1.MediaSpec{
				ESXi:    v1alpha1.OVFSource{OVFURL: "http://ova/esxi.ova"},
				VCenter: v1alpha1.OVFSource{OVFURL: "http://ova/vcsa.ova"},
			},
			Sizing: v1alpha1.Sizing{CPUs: 8, MemoryMiB: 16384, DiskGiB: 1024},
			FailureDomains: []v1alpha1.FailureDomain{
				{Name: "zone-1", Datacenter: "cidatacenter-nested-0", Cluster: "cicluster-nested-0", Networks: []string{"VM Network"}},
				{Name: "zone-2", Datacenter: "cidatacenter-nested-0", Cluster: "cicluster-nested-0", Networks: []string{"VM Network"}},
			},
			Hosts: []v1alpha1.Host{
				{Name: "ci-op-abc-1-1", FailureDomain: "zone-1"},
				{Name: "ci-op-abc-1-2", FailureDomain: "zone-2"},
			},
		},
	}
	top, err := platform.Derive(e)
	if err != nil {
		panic(err)
	}
	return e, top
}

// recordingFabric records the order of calls and can fail at a chosen step.
type recordingFabric struct {
	calls  []string
	failAt string
	// notReady makes the failing step report ensure.ErrNotReady instead.
	notReady bool
	objects  int
	deletes  []string
	delErr   error
}

func (f *recordingFabric) record(label string) ([]v1alpha1.ObservedObject, error) {
	f.calls = append(f.calls, label)
	if f.failAt == label {
		if f.notReady {
			return []v1alpha1.ObservedObject{Object("Datacenter", "cidatacenter-nested-0")},
				fmt.Errorf("%w: host has no address yet", ensure.ErrNotReady)
		}
		return []v1alpha1.ObservedObject{Object("Datacenter", "cidatacenter-nested-0")},
			errors.New("vSphere said no")
	}
	out := make([]v1alpha1.ObservedObject, 0, f.objects)
	for i := 0; i < f.objects; i++ {
		out = append(out, Object("Datacenter", "cidatacenter-nested-0"))
	}
	return out, nil
}

func (f *recordingFabric) EnsureDatacenters(context.Context, *v1alpha1.NestedEnvironment, *platform.Topology) ([]v1alpha1.ObservedObject, error) {
	return f.record("datacenters")
}

func (f *recordingFabric) EnsureClusters(context.Context, *v1alpha1.NestedEnvironment, *platform.Topology) ([]v1alpha1.ObservedObject, error) {
	return f.record("clusters")
}

func (f *recordingFabric) EnsureHosts(context.Context, *v1alpha1.NestedEnvironment, *platform.Topology) ([]v1alpha1.ObservedObject, error) {
	return f.record("hosts")
}

func (f *recordingFabric) EnsureHostConfig(context.Context, *v1alpha1.NestedEnvironment, *platform.Topology) ([]v1alpha1.ObservedObject, error) {
	return f.record("host config")
}

func (f *recordingFabric) EnsureDatastores(context.Context, *v1alpha1.NestedEnvironment, *platform.Topology) ([]v1alpha1.ObservedObject, error) {
	return f.record("datastores")
}

func (f *recordingFabric) EnsureSharedDatastore(context.Context, *v1alpha1.NestedEnvironment, *platform.Topology) ([]v1alpha1.ObservedObject, error) {
	return f.record("shared datastore")
}

func (f *recordingFabric) EnsureDvs(context.Context, *v1alpha1.NestedEnvironment, *platform.Topology) ([]v1alpha1.ObservedObject, error) {
	return f.record("dvswitch")
}

func (f *recordingFabric) EnsureDvsHosts(context.Context, *v1alpha1.NestedEnvironment, *platform.Topology) ([]v1alpha1.ObservedObject, error) {
	return f.record("dvs host")
}

func (f *recordingFabric) EnsurePortGroups(context.Context, *v1alpha1.NestedEnvironment, *platform.Topology) ([]v1alpha1.ObservedObject, error) {
	return f.record("portgroups")
}

func (f *recordingFabric) EnsureTags(context.Context, *v1alpha1.NestedEnvironment, *platform.Topology) ([]v1alpha1.ObservedObject, error) {
	return f.record("tags")
}

func (f *recordingFabric) EnsureHostGroups(context.Context, *v1alpha1.NestedEnvironment, *platform.Topology) ([]v1alpha1.ObservedObject, error) {
	return f.record("host groups")
}

func (f *recordingFabric) DeleteStep(_ context.Context, _ *v1alpha1.NestedEnvironment, _ *controller.DeleteScope, step string) error {
	f.deletes = append(f.deletes, step)
	return f.delErr
}

func TestPhaseName(t *testing.T) {
	if got := New(nil).Name(); got != "fabric" {
		t.Errorf("Name() = %q, want fabric", got)
	}
}

// The order is the whole point of this phase: a host before its cluster, a
// datastore before its host, or a tag before the object it tags, all fail.
func TestReconcileRunsTheStepsInDependencyOrder(t *testing.T) {
	e, top := env()
	f := &recordingFabric{objects: 1}
	p := New(f)

	if _, err := p.Reconcile(context.Background(), e, top); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	want := []string{"datacenters", "clusters", "hosts", "host config", "datastores", "shared datastore", "dvswitch", "dvs host", "portgroups", "tags", "host groups"}
	if !reflect.DeepEqual(f.calls, want) {
		t.Fatalf("call order = %v, want %v", f.calls, want)
	}
}

func TestReconcileStopsAtTheFirstFailureAndReportsWhatExists(t *testing.T) {
	e, top := env()
	f := &recordingFabric{objects: 2, failAt: "datastores"}
	p := New(f)

	res, err := p.Reconcile(context.Background(), e, top)
	if err == nil {
		t.Fatal("Reconcile swallowed a step failure")
	}
	if f.calls[len(f.calls)-1] != "datastores" {
		t.Fatalf("kept going after the failure: %v", f.calls)
	}
	// Four successful steps before "datastores", two objects each, plus the one
	// object the failing step reported.
	if want := 4*f.objects + 1; len(res.Objects) != want {
		t.Errorf("Result.Objects = %d, want %d (predecessors plus the failing step's)", len(res.Objects), want)
	}
	if len(e.Status.Objects) != 0 {
		t.Error("the phase wrote status directly; status belongs to the controller")
	}
}

func TestReconcileIsDoneWhenEveryStepSucceeds(t *testing.T) {
	e, top := env()
	f := &recordingFabric{objects: 1}
	p := New(f)

	res, err := p.Reconcile(context.Background(), e, top)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !res.Done {
		t.Fatal("Done = false after every step succeeded")
	}
	if res.RequeueAfter != 0 {
		t.Errorf("RequeueAfter = %v, want 0 for a synchronous phase", res.RequeueAfter)
	}
	if len(res.Objects) != 11 {
		t.Errorf("Result.Objects = %d, want one per step", len(res.Objects))
	}
}

func TestReconcileRequiresAnImplementation(t *testing.T) {
	e, top := env()
	if _, err := New(nil).Reconcile(context.Background(), e, top); err == nil {
		t.Fatal("Reconcile ran without an implementation")
	}
}

// Teardown must be the exact reverse of creation, enforced by the phase: a
// datacenter deleted before its clusters wedges on ResourceInUse.
func TestDeleteRunsTheStepsInReverseOrder(t *testing.T) {
	e, top := env()
	f := &recordingFabric{}
	if err := New(f).Delete(context.Background(), e, &controller.DeleteScope{Environment: e.Name, Topology: top}); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	want := []string{"host groups", "tags", "portgroups", "dvs host", "dvswitch", "shared datastore", "datastores", "host config", "hosts", "clusters", "datacenters"}
	if !reflect.DeepEqual(f.deletes, want) {
		t.Fatalf("delete order = %v, want %v", f.deletes, want)
	}

	f2 := &recordingFabric{delErr: errors.New("vCenter unreachable")}
	if err := New(f2).Delete(context.Background(), e, &controller.DeleteScope{Environment: e.Name}); err == nil {
		t.Fatal("Delete swallowed a blocked teardown")
	}
}

func TestDeleteWithoutAnImplementationIsANoOp(t *testing.T) {
	e, _ := env()
	if err := New(nil).Delete(context.Background(), e, &controller.DeleteScope{Environment: e.Name}); err != nil {
		t.Fatalf("Delete: %v", err)
	}
}

// An environment created before spec.deploymentTarget existed names no placement,
// so the fabric steps cannot find their objects. They are skipped — not failed —
// so the VM reclaim still runs, and the reason travels to status (design §8).
func TestDeleteSkipsWithoutADeploymentTarget(t *testing.T) {
	e, top := env()
	e.Spec.DeploymentTarget = v1alpha1.DeploymentTarget{}
	f := &recordingFabric{}

	err := New(f).Delete(context.Background(), e, &controller.DeleteScope{Environment: e.Name, Topology: top})
	var skip *controller.Skipped
	if !errors.As(err, &skip) {
		t.Fatalf("Delete = %v, want a *controller.Skipped", err)
	}
	if skip.Reason == "" {
		t.Error("the skip does not say why, so status cannot explain the remainder")
	}
	if len(f.deletes) != 0 {
		t.Errorf("delete steps = %v, want none without a target", f.deletes)
	}
}

// A host that exists but is not usable yet (booting, waiting for DHCP) must make
// the phase requeue, not degrade the environment: CI reads Degraded as a hard
// failure, and a nested ESXi takes minutes to become reachable.
func TestReconcileRequeuesWhenAnObjectIsNotReadyYet(t *testing.T) {
	e, top := env()
	f := &recordingFabric{failAt: "hosts", notReady: true}
	p := New(f)

	res, err := p.Reconcile(context.Background(), e, top)
	if err != nil {
		t.Fatalf("Reconcile failed on a not-ready host: %v", err)
	}
	if res.Done {
		t.Error("Reconcile reported Done while a host is not ready")
	}
	if res.RequeueAfter != retryInterval {
		t.Errorf("RequeueAfter = %v, want %v", res.RequeueAfter, retryInterval)
	}
	if len(res.Objects) == 0 {
		t.Error("Reconcile dropped what it had already observed")
	}
}

// nestedUser is the SSO admin the appliance is configured with, and the only
// account the nested vCenter below accepts: a connection that reuses the hosting
// vCenter's username from the Secret is refused, as it is in production.
const nestedUser = "administrator@vsphere.local"

// credentialClient is the Secret the environment names. Its username is the
// *hosting* vCenter's, which is the point of these tests.
func credentialClient(t *testing.T, e *v1alpha1.NestedEnvironment) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("scheme: %v", err)
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: e.Spec.CredentialsSecret.Name, Namespace: e.Namespace},
		Data: map[string][]byte{
			"vc.username": []byte("ci-bot@corp.local"),
			"vc.password": []byte("hunter2"),
		},
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()
}

// startNestedVCSim brings up a nested vCenter and the fabric that tears it down.
func startNestedVCSim(t *testing.T) (*v1alpha1.NestedEnvironment, *platform.Topology, *VSphereFabric) {
	t.Helper()
	m := simulator.VPX()
	if err := m.Create(); err != nil {
		t.Fatalf("vcsim model: %v", err)
	}
	m.Service.Listen = &neturl.URL{User: neturl.UserPassword(nestedUser, "hunter2")}
	m.Service.TLS = &tls.Config{}
	srv := m.Service.NewServer()
	t.Cleanup(srv.Close)

	e, top := env()
	e.Status.VCenter = &v1alpha1.ObservedVCenter{Address: srv.URL.Host}
	f := &VSphereFabric{
		Client: credentialClient(t, e),
		Cache:  vsphere.NewCache(vsphere.CacheOptions{}),
	}
	t.Cleanup(func() { f.Cache.Close(context.Background()) })
	return e, top, f
}

// The nested vCenter's admin is administrator@<domain>, the account the appliance
// was configured with; the Secret's username is the hosting vCenter's and must
// never reach it.
func TestNestedConfigUsesTheAppliancesSSOAdmin(t *testing.T) {
	e, _ := env()
	e.Status.VCenter = &v1alpha1.ObservedVCenter{Address: "10.0.0.9:443"}
	f := &VSphereFabric{Client: credentialClient(t, e)}

	for _, tc := range []struct{ domain, want string }{
		{"", "administrator@vsphere.local"},
		{"custom.local", "administrator@custom.local"},
	} {
		e.Spec.VCenter.Domain = tc.domain
		cfg, err := f.nestedConfig(context.Background(), e)
		if err != nil {
			t.Fatalf("nestedConfig: %v", err)
		}
		if cfg.Username != tc.want {
			t.Errorf("domain %q: Username = %q, want %q", tc.domain, cfg.Username, tc.want)
		}
		if cfg.Password != "hunter2" {
			t.Errorf("domain %q: Password = %q, want the Secret's", tc.domain, cfg.Password)
		}
		if cfg.URL != "https://10.0.0.9:443/sdk" {
			t.Errorf("domain %q: URL = %q, want the appliance's", tc.domain, cfg.URL)
		}
	}
}

// Teardown is retried and the nested vCenter may be gone already, so every step
// must tolerate a datacenter that is not there — including the lookups that would
// otherwise need one to be pinned to.
func TestDeleteStepToleratesANestedVCenterThatIsAlreadyGone(t *testing.T) {
	e, top, f := startNestedVCSim(t)
	scope := &controller.DeleteScope{Environment: e.Name, Topology: top}

	// The teardown order, so the datacenters step runs last as it does in Delete.
	for _, step := range []string{
		"host groups", "tags", "portgroups", "dvs host", "dvswitch",
		"shared datastore", "datastores", "host config", "hosts", "clusters", "datacenters",
	} {
		if err := f.DeleteStep(context.Background(), e, scope, step); err != nil {
			t.Errorf("DeleteStep(%q) on a nested vCenter with nothing in it: %v", step, err)
		}
	}
}

// The nested vCenter is ephemeral: the fabric is the last thing torn down in it,
// so its client must not outlive the pass, or the session and keepalive goroutine
// leak for the whole cache TTL (design §14.10).
func TestDeleteStepDropsTheNestedClientAfterTheDatacenters(t *testing.T) {
	e, top, f := startNestedVCSim(t)
	ctx := context.Background()
	scope := &controller.DeleteScope{Environment: e.Name, Topology: top}

	c, err := f.connect(ctx, e)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if _, err := ensure.EnsureDatacenter(ctx, c.Client, c.Finder(), "cidatacenter-nested-0"); err != nil {
		t.Fatalf("EnsureDatacenter: %v", err)
	}
	// Every other step finds the datacenter it needs and its objects gone.
	for _, step := range []string{"dvswitch", "hosts", "clusters"} {
		if err := f.DeleteStep(ctx, e, scope, step); err != nil {
			t.Fatalf("DeleteStep(%q): %v", step, err)
		}
	}
	switch err := f.DeleteStep(ctx, e, scope, "datacenters"); {
	case err != nil:
		t.Fatalf("DeleteStep(datacenters): %v", err)
	}
	if got := f.Cache.Len(); got != 0 {
		t.Errorf("the cache still holds %d nested clients after the datacenters step", got)
	}

	// Gone, not just unlinked from the cache.
	cfg, err := f.nestedConfig(ctx, e)
	if err != nil {
		t.Fatalf("nestedConfig: %v", err)
	}
	fresh, err := vsphere.New(ctx, cfg)
	if err != nil {
		t.Fatalf("reconnect: %v", err)
	}
	defer fresh.Logout(context.Background())
	if _, err := fresh.FinderAt(ctx, "cidatacenter-nested-0"); err == nil {
		t.Error("the nested datacenter still exists after its delete step")
	}
}
