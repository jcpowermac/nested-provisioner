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
	"errors"
	"fmt"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/jcpowermac/nested-provisioner/api/v1alpha1"
	"github.com/jcpowermac/nested-provisioner/internal/controller"
	"github.com/jcpowermac/nested-provisioner/internal/platform"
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
