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
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/jcpowermac/nested-provisioner/api/v1alpha1"
	"github.com/jcpowermac/nested-provisioner/internal/controller"
	"github.com/jcpowermac/nested-provisioner/internal/platform"
)

func env() (*v1alpha1.NestedEnvironment, *platform.Topology) {
	e := &v1alpha1.NestedEnvironment{
		ObjectMeta: metav1.ObjectMeta{Name: "ci-op-abc-1", Namespace: "vsphere-infra-helpers"},
		Spec: v1alpha1.NestedEnvironmentSpec{
			CredentialsSecret: corev1.LocalObjectReference{Name: "nested-vcenter"},
			DeploymentTarget: v1alpha1.DeploymentTarget{
				Server: "https://vc/sdk", Datacenter: "wldn-130-DC", ComputeCluster: "wldn-130-cl01",
				Datastore: "wldn-130-cl01-vsan01", Networks: []string{"ci-vlan-981"},
			},
			Media: v1alpha1.MediaSpec{
				ESXi:    v1alpha1.OVFSource{OVFURL: "http://ova/esxi.ova"},
				VCenter: v1alpha1.OVFSource{OVFURL: "http://ova/vcsa.ova"},
			},
			Sizing: v1alpha1.Sizing{CPUs: 8, MemoryMiB: 16384, DiskGiB: 1024},
			Hosts: []v1alpha1.Host{
				{Name: "ci-op-abc-1-1", FailureDomain: "zone-1"},
				{Name: "ci-op-abc-1-2", FailureDomain: "zone-1"},
				{Name: "ci-op-abc-1-3", FailureDomain: "zone-2"},
				{Name: "ci-op-abc-1-4", FailureDomain: "zone-2"},
			},
			FailureDomains: []v1alpha1.FailureDomain{
				{Name: "zone-1", Datacenter: "cidatacenter-nested-0", Cluster: "cicluster-nested-0", Networks: []string{"VM Network"}},
				{Name: "zone-2", Datacenter: "cidatacenter-nested-0", Cluster: "cicluster-nested-3", Networks: []string{"VM Network"}},
			},
		},
	}
	top, err := platform.Derive(e)
	if err != nil {
		panic(err)
	}
	return e, top
}

// fakeProvisioner records what the phase asked for.
type fakeProvisioner struct {
	mu          sync.Mutex
	folderCalls int
	hostCalls   []string
	vcCalls     int
	deletes     []string

	inFlight    int
	maxInFlight int
	delay       time.Duration

	hostsReady bool
	hostErr    error
	folderErr  error
	deleteErr  error
	reclaims   int
	reclaimErr error

	prunes   []string
	pruneErr error
}

func (f *fakeProvisioner) EnsureFolder(context.Context, *v1alpha1.NestedEnvironment, *platform.Topology) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.folderCalls++
	return f.folderErr
}

func (f *fakeProvisioner) EnsureHost(_ context.Context, _ *v1alpha1.NestedEnvironment, _ *platform.Topology, host string) (Host, error) {
	f.mu.Lock()
	f.hostCalls = append(f.hostCalls, host)
	f.inFlight++
	if f.inFlight > f.maxInFlight {
		f.maxInFlight = f.inFlight
	}
	delay := f.delay
	f.mu.Unlock()

	if delay > 0 {
		time.Sleep(delay)
	}

	f.mu.Lock()
	f.inFlight--
	f.mu.Unlock()

	if f.hostErr != nil {
		return Host{}, f.hostErr
	}
	return Host{Name: host, ManagedObjectID: "vm-" + host, Address: "10.0.0.5", PoweredOn: f.hostsReady}, nil
}

func (f *fakeProvisioner) DeleteHost(_ context.Context, _ *v1alpha1.NestedEnvironment, _ *controller.DeleteScope, host string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletes = append(f.deletes, host)
	return f.deleteErr
}

func (f *fakeProvisioner) Reclaim(_ context.Context, _ *v1alpha1.NestedEnvironment) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reclaims++
	return f.reclaimErr
}

func (f *fakeProvisioner) PruneHosts(_ context.Context, _ *v1alpha1.NestedEnvironment, top *platform.Topology) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prunes = append(f.prunes, top.Hosts...)
	return nil, f.pruneErr
}

func TestPhaseName(t *testing.T) {
	if got := New(nil, 0).Name(); got != "vms" {
		t.Errorf("Name() = %q, want vms", got)
	}
}

func TestReconcileIsNotDoneWhileHostsArePoweringOn(t *testing.T) {
	e, top := env()
	f := &fakeProvisioner{hostsReady: false}
	p := New(f, 4)

	res, err := p.Reconcile(context.Background(), e, top)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if res.Done {
		t.Fatal("Done = true while hosts are not powered on")
	}
	if res.RequeueAfter <= 0 {
		t.Error("no requeue requested while waiting for hosts")
	}
	if f.folderCalls != 1 {
		t.Errorf("folder ensured %d times, want 1", f.folderCalls)
	}
	if len(f.hostCalls) != 4 {
		t.Errorf("EnsureHost called %d times, want 4 (2 per failure domain)", len(f.hostCalls))
	}
	// Hosts are reported even while they are still coming up, through Result so
	// the controller can fold them into status.
	if len(res.Objects) != 4 {
		t.Fatalf("Result.Objects = %d, want 4", len(res.Objects))
	}
	// The phase must not write status itself: the controller merges Results and
	// would prune anything the phase wrote directly.
	if len(e.Status.Objects) != 0 {
		t.Fatalf("phase wrote %d objects into status directly", len(e.Status.Objects))
	}
}

func TestReconcileDoneWhenEveryHostIsReady(t *testing.T) {
	e, top := env()
	f := &fakeProvisioner{hostsReady: true}
	p := New(f, 4)

	res, err := p.Reconcile(context.Background(), e, top)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !res.Done {
		t.Fatal("Done = false with every host powered on and addressed")
	}
	if len(res.Objects) != 4 {
		t.Fatalf("Result.Objects = %d, want 4", len(res.Objects))
	}
	// Object order follows the topology, which is what makes a stuck host
	// identifiable from status.
	for i, obj := range res.Objects {
		if obj.Name != top.Hosts[i] {
			t.Errorf("Result.Objects[%d] = %q, want %q", i, obj.Name, top.Hosts[i])
		}
	}
	if e.Status.VCenter != nil {
		t.Error("the vms phase set status.vcenter; that belongs to the vcenter phase (M2)")
	}
}

// Hosts must be provisioned in parallel: the Ansible's serial: 1 is the wall
// clock problem this rewrite exists to fix.
func TestReconcileProvisionsHostsInParallel(t *testing.T) {
	e, top := env()
	f := &fakeProvisioner{hostsReady: false, delay: 30 * time.Millisecond}
	p := New(f, 4)

	if _, err := p.Reconcile(context.Background(), e, top); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if f.maxInFlight < 2 {
		t.Fatalf("max concurrent EnsureHost = %d, want at least 2", f.maxInFlight)
	}
}

func TestReconcileRespectsTheConcurrencyLimit(t *testing.T) {
	e, top := env()
	f := &fakeProvisioner{hostsReady: false, delay: 20 * time.Millisecond}
	p := New(f, 1)

	if _, err := p.Reconcile(context.Background(), e, top); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if f.maxInFlight != 1 {
		t.Fatalf("max concurrent EnsureHost = %d with limit 1", f.maxInFlight)
	}
}

func TestReconcileHostErrorIsAPhaseError(t *testing.T) {
	e, top := env()
	f := &fakeProvisioner{hostErr: errors.New("clone refused: no space left on datastore")}
	p := New(f, 4)

	_, err := p.Reconcile(context.Background(), e, top)
	if err == nil {
		t.Fatal("Reconcile swallowed a host error")
	}
}

func TestReconcileFolderErrorIsAPhaseError(t *testing.T) {
	e, top := env()
	f := &fakeProvisioner{folderErr: errors.New("datacenter not found")}
	p := New(f, 4)

	if _, err := p.Reconcile(context.Background(), e, top); err == nil {
		t.Fatal("Reconcile swallowed a folder error")
	}
	if len(f.hostCalls) != 0 {
		t.Error("hosts were cloned without a folder")
	}
}

// Teardown removes every host, in reverse of creation order.
func TestDeleteRemovesHostsInReverse(t *testing.T) {
	e, top := env()
	f := &fakeProvisioner{}
	p := New(f, 4)

	scope := &controller.DeleteScope{Environment: e.Name, OwnerLabel: controller.OwnerLabel, Topology: top}
	if err := p.Delete(context.Background(), e, scope); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if len(f.deletes) != len(top.Hosts) {
		t.Fatalf("deletes = %v, want one per host", f.deletes)
	}
	if f.deletes[0] != top.Hosts[len(top.Hosts)-1] {
		t.Errorf("first delete = %q, want the last created host %q", f.deletes[0], top.Hosts[len(top.Hosts)-1])
	}
}

// Teardown must still work when the spec is invalid and the topology is absent:
// it falls back to the host names the environment reported.
func TestDeleteFallsBackToStatusObjects(t *testing.T) {
	e, _ := env()
	e.Status.Objects = []v1alpha1.ObservedObject{
		{Kind: "VirtualMachine", Name: "ci-op-abc-1-1"},
		{Kind: "VirtualMachine", Name: "ci-op-abc-1-vcenter"},
	}
	f := &fakeProvisioner{}
	p := New(f, 4)

	if err := p.Delete(context.Background(), e, &controller.DeleteScope{Environment: e.Name}); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if len(f.deletes) != 1 || f.deletes[0] != "ci-op-abc-1-1" {
		t.Fatalf("deletes = %v, want only the host from status", f.deletes)
	}
}

func TestDeleteReportsABlockedTeardown(t *testing.T) {
	e, top := env()
	f := &fakeProvisioner{deleteErr: errors.New("vCenter unreachable")}
	p := New(f, 4)

	scope := &controller.DeleteScope{Environment: e.Name, OwnerLabel: controller.OwnerLabel, Topology: top}
	if err := p.Delete(context.Background(), e, scope); err == nil {
		t.Fatal("Delete swallowed a blocked teardown")
	}
}

// An environment created before spec.deploymentTarget existed has no inventory to
// look its hosts up in, so teardown reclaims them by name and owner annotation
// instead of failing at the first lookup (design §8).
func TestDeleteReclaimsWhenTheDeploymentTargetIsEmpty(t *testing.T) {
	e, top := env()
	e.Spec.DeploymentTarget = v1alpha1.DeploymentTarget{}
	f := &fakeProvisioner{}

	scope := &controller.DeleteScope{Environment: e.Name, OwnerLabel: controller.OwnerLabel, Topology: top}
	if err := New(f, 4).Delete(context.Background(), e, scope); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if f.reclaims != 1 {
		t.Errorf("reclaims = %d, want 1", f.reclaims)
	}
	if len(f.deletes) != 0 {
		t.Errorf("named deletes = %v, want none: there is no inventory to look them up in", f.deletes)
	}
}

// With a deployment target nothing changes: the hosts are still deleted by name.
func TestDeleteNamesTheHostsWhenTheDeploymentTargetIsSet(t *testing.T) {
	e, top := env()
	f := &fakeProvisioner{}

	scope := &controller.DeleteScope{Environment: e.Name, OwnerLabel: controller.OwnerLabel, Topology: top}
	if err := New(f, 4).Delete(context.Background(), e, scope); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if f.reclaims != 0 {
		t.Errorf("reclaims = %d, want 0 when the spec names a placement", f.reclaims)
	}
	if len(f.deletes) != len(top.Hosts) {
		t.Errorf("deletes = %v, want one per host", f.deletes)
	}
}
