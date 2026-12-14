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

package vcenter

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/jcpowermac/nested-provisioner/api/v1alpha1"
	"github.com/jcpowermac/nested-provisioner/internal/controller"
	"github.com/jcpowermac/nested-provisioner/internal/platform"
	"github.com/jcpowermac/nested-provisioner/internal/vsphere"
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
			VCenter: v1alpha1.VCenterOptions{Domain: "vsphere.local", DeploymentOption: "tiny"},
			Sizing:  v1alpha1.Sizing{CPUs: 8, MemoryMiB: 16384, DiskGiB: 1024},
			FailureDomains: []v1alpha1.FailureDomain{{
				Name: "zone-1", Datacenter: "cidatacenter-nested-0",
				Cluster: "cicluster-nested-0", Networks: []string{"VM Network"},
			}},
			Hosts: []v1alpha1.Host{{Name: "ci-op-abc-1-1", FailureDomain: "zone-1"}},
		},
	}
	top, err := platform.Derive(e)
	if err != nil {
		panic(err)
	}
	return e, top
}

type fakeProvisioner struct {
	calls   int
	deletes int
	state   Appliance
	err     error
	delErr  error
}

func (f *fakeProvisioner) EnsureVCenter(context.Context, *v1alpha1.NestedEnvironment, *platform.Topology) (Appliance, error) {
	f.calls++
	if f.err != nil {
		return Appliance{}, f.err
	}
	return f.state, nil
}

func (f *fakeProvisioner) DeleteVCenter(context.Context, *v1alpha1.NestedEnvironment, *controller.DeleteScope) error {
	f.deletes++
	return f.delErr
}

func TestPhaseName(t *testing.T) {
	if got := New(nil).Name(); got != "vcenter" {
		t.Errorf("Name() = %q, want vcenter", got)
	}
}

func TestReconcileRequeuesWhileTheApplianceIsBooting(t *testing.T) {
	e, top := env()
	f := &fakeProvisioner{state: Appliance{Name: "ci-op-abc-1-vcenter", PoweredOn: true, Ready: false}}
	p := New(f)

	res, err := p.Reconcile(context.Background(), e, top)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if res.Done {
		t.Fatal("Done = true before the vCenter API answered")
	}
	if res.RequeueAfter <= 0 {
		t.Error("no requeue requested while the appliance boots")
	}
	if res.VCenter != nil {
		t.Error("status.vcenter set before the appliance was ready")
	}
	if len(res.Objects) != 1 || res.Objects[0].Name != "ci-op-abc-1-vcenter" {
		t.Fatalf("Result.Objects = %+v, want the appliance", res.Objects)
	}
}

// Ready is only true when the API answers *and* the certificate is in hand,
// because the CI step copies both into SHARED_DIR.
func TestReconcileSetsVCenterStatusOnlyWhenComplete(t *testing.T) {
	e, top := env()
	// The confirming read from an earlier pass, already folded into status by
	// the controller: with the bundle unchanged, this pass finishes.
	e.Status.VCenter = &v1alpha1.ObservedVCenter{Address: "10.0.0.9", CACert: "PEM"}
	f := &fakeProvisioner{state: Appliance{
		Name: "ci-op-abc-1-vcenter", PoweredOn: true, Ready: true,
		Address: "10.0.0.9", CACert: "PEM",
	}}
	p := New(f)

	res, err := p.Reconcile(context.Background(), e, top)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !res.Done {
		t.Fatal("Done = false with a ready appliance")
	}
	if res.VCenter == nil || res.VCenter.Address != "10.0.0.9" || res.VCenter.CACert != "PEM" {
		t.Fatalf("Result.VCenter = %+v", res.VCenter)
	}
	if res.VCenter.Server != "10.0.0.9" {
		t.Errorf("server = %q, want the address the installer dials", res.VCenter.Server)
	}
}

func TestReconcileRequiresACertificate(t *testing.T) {
	e, top := env()
	f := &fakeProvisioner{state: Appliance{
		Name: "ci-op-abc-1-vcenter", PoweredOn: true, Ready: true, Address: "10.0.0.9",
	}}
	p := New(f)

	res, err := p.Reconcile(context.Background(), e, top)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if res.Done {
		t.Fatal("Done = true without a CA certificate")
	}
}

// A failed bundle fetch is a wait, not a fault: the appliance is reported not
// ready and the phase requeues, exactly as while it boots. Only an empty
// status.vcenter.caCert would be worse than waiting.
func TestReconcileRequeuesWhenTheCABundleFetchFailed(t *testing.T) {
	e, top := env()
	prov := &VSphereProvisioner{
		Prober:        func(context.Context, string, vsphere.Config) error { return nil },
		CACertFetcher: func(context.Context, string) (string, error) { return "", errors.New("status 500") },
	}
	appliance := prov.observeAPI(context.Background(),
		Appliance{Name: "ci-op-abc-1-vcenter", Address: "10.0.0.9", PoweredOn: true}, vsphere.Config{})

	res, err := New(&fakeProvisioner{state: appliance}).Reconcile(context.Background(), e, top)
	if err != nil {
		t.Fatalf("Reconcile reported a fault for a failed fetch: %v", err)
	}
	if res.Done {
		t.Fatal("Done = true without a CA certificate")
	}
	if res.RequeueAfter <= 0 {
		t.Error("no requeue requested after a failed fetch")
	}
	if res.VCenter != nil {
		t.Error("status.vcenter set without a CA certificate")
	}
}

func TestReconcileErrorIsAPhaseError(t *testing.T) {
	e, top := env()
	p := New(&fakeProvisioner{err: errors.New("OVF property guestinfo.password rejected")})

	if _, err := p.Reconcile(context.Background(), e, top); err == nil {
		t.Fatal("Reconcile swallowed a deploy error")
	}
}

func TestDeleteRemovesTheAppliance(t *testing.T) {
	e, top := env()
	f := &fakeProvisioner{}
	p := New(f)

	scope := &controller.DeleteScope{Environment: e.Name, OwnerLabel: controller.OwnerLabel, Topology: top}
	if err := p.Delete(context.Background(), e, scope); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if f.deletes != 1 {
		t.Fatalf("DeleteVCenter called %d times, want 1", f.deletes)
	}
}

func TestDeleteReportsABlockedTeardown(t *testing.T) {
	e, top := env()
	p := New(&fakeProvisioner{delErr: errors.New("vCenter unreachable")})
	if err := p.Delete(context.Background(), e, &controller.DeleteScope{Environment: e.Name, Topology: top}); err == nil {
		t.Fatal("Delete swallowed a blocked teardown")
	}
}

// An environment created before spec.deploymentTarget existed names no placement,
// so the appliance cannot be looked up here. The vms phase reclaims its VM by
// owner annotation, so this phase skips rather than failing the teardown (§8).
func TestDeleteSkipsWithoutADeploymentTarget(t *testing.T) {
	e, top := env()
	e.Spec.DeploymentTarget = v1alpha1.DeploymentTarget{}
	f := &fakeProvisioner{}

	err := New(f).Delete(context.Background(), e, &controller.DeleteScope{Environment: e.Name, Topology: top})
	var skip *controller.Skipped
	if !errors.As(err, &skip) {
		t.Fatalf("Delete = %v, want a *controller.Skipped", err)
	}
	if skip.Reason == "" {
		t.Error("the skip does not say why, so status cannot explain the remainder")
	}
	if f.deletes != 0 {
		t.Errorf("DeleteVCenter called %d times, want none without a target", f.deletes)
	}
}

func TestNewDefaultsTheRequeue(t *testing.T) {
	p := New(nil)
	if p.requeue != retryInterval {
		t.Errorf("requeue = %v, want %v", p.requeue, retryInterval)
	}
	if time.Duration(p.requeue) <= 0 {
		t.Error("requeue must be positive or a blocked appliance is never retried")
	}
}

// The appliance can regenerate its certificate during first boot, so the first
// read can be the pre-regeneration bundle (design Appendix A row 11): the phase
// publishes what it read but reports Done only once a second pass reads the
// same bundle, and a later regeneration is picked up the same way.
func TestReconcileRequiresAStableCertificate(t *testing.T) {
	e, top := env()
	f := &fakeProvisioner{state: Appliance{
		Name: "ci-op-abc-1-vcenter", PoweredOn: true, Ready: true,
		Address: "10.0.0.9", CACert: "PEM",
	}}
	p := New(f)

	res, err := p.Reconcile(context.Background(), e, top)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if res.Done {
		t.Fatal("Done = true on the first certificate read")
	}
	if res.VCenter == nil || res.VCenter.CACert != "PEM" {
		t.Fatalf("the first read was not published: %+v", res.VCenter)
	}
	if res.RequeueAfter <= 0 {
		t.Error("no requeue requested for the confirming read")
	}

	// The controller folds the observation into status; the next pass reads the
	// same bundle and finishes.
	e.Status.VCenter = res.VCenter
	res, err = p.Reconcile(context.Background(), e, top)
	if err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}
	if !res.Done {
		t.Fatal("Done = false after two identical reads")
	}

	// A regenerated certificate: published, and Done withdrawn until it holds.
	f.state.CACert = "PEM-REGENERATED"
	res, err = p.Reconcile(context.Background(), e, top)
	if err != nil {
		t.Fatalf("Reconcile after regeneration: %v", err)
	}
	if res.Done {
		t.Fatal("Done = true on a changed certificate")
	}
	if res.VCenter == nil || res.VCenter.CACert != "PEM-REGENERATED" {
		t.Fatalf("the regenerated certificate was not published: %+v", res.VCenter)
	}
}
