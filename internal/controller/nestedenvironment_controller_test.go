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
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/jcpowermac/nested-provisioner/api/v1alpha1"
	"github.com/jcpowermac/nested-provisioner/internal/platform"
)

func newScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatalf("add clientgo scheme: %v", err)
	}
	if err := v1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("add nested scheme: %v", err)
	}
	return s
}

func newEnv() *v1alpha1.NestedEnvironment {
	return &v1alpha1.NestedEnvironment{
		ObjectMeta: metav1.ObjectMeta{
			Name: "ci-op-abc-1", Namespace: "vsphere-infra-helpers",
			CreationTimestamp: metav1.NewTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
		},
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
			Hosts: []v1alpha1.Host{
				{Name: "ci-op-abc-1-1", FailureDomain: "zone-1"},
				{Name: "ci-op-abc-1-2", FailureDomain: "zone-1"},
			},
			DatastoreSharing: "Shared",
			FailureDomains: []v1alpha1.FailureDomain{
				{Name: "zone-1", Datacenter: "cidatacenter-nested-0", Cluster: "cicluster-nested-0", Networks: []string{"VM Network"}},
			},
		},
	}
}

// stubPhase records calls and returns whatever the test scripts.
type stubPhase struct {
	name    string
	mu      sync.Mutex
	calls   int
	deletes int
	done    bool
	requeue time.Duration
	err     error
	delErr  error
	objects []v1alpha1.ObservedObject
	reason  string
	message string
}

func (s *stubPhase) Name() string { return s.name }

func (s *stubPhase) Reconcile(_ context.Context, _ *v1alpha1.NestedEnvironment, _ *platform.Topology) (Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	res := Result{Done: s.done, RequeueAfter: s.requeue, Objects: s.objects, Reason: s.reason, Message: s.message}
	return res, s.err
}

func (s *stubPhase) Delete(_ context.Context, _ *v1alpha1.NestedEnvironment, _ *DeleteScope) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deletes++
	return s.delErr
}

func (s *stubPhase) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func newReconciler(t *testing.T, phases []Phase, objs ...client.Object) (*Reconciler, client.Client) {
	t.Helper()
	s := newScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(objs...).
		WithStatusSubresource(&v1alpha1.NestedEnvironment{}).
		Build()
	return &Reconciler{
		Client: c,
		Scheme: s,
		Phases: phases,
		Clock:  func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) },
	}, c
}

func reconcile(t *testing.T, r *Reconciler, name string) ctrl.Result {
	t.Helper()
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{
		Namespace: "vsphere-infra-helpers", Name: name,
	}})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	return res
}

func get(t *testing.T, c client.Client, name string) *v1alpha1.NestedEnvironment {
	t.Helper()
	var env v1alpha1.NestedEnvironment
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "vsphere-infra-helpers", Name: name}, &env); err != nil {
		t.Fatalf("get: %v", err)
	}
	return &env
}

func condition(env *v1alpha1.NestedEnvironment, want string) *metav1.Condition {
	for i := range env.Status.Conditions {
		if env.Status.Conditions[i].Type == want {
			return &env.Status.Conditions[i]
		}
	}
	return nil
}

func TestReconcileBecomesReady(t *testing.T) {
	env := newEnv()
	p := &stubPhase{name: "media", done: true, objects: []v1alpha1.ObservedObject{
		{Kind: "Datacenter", Name: "cidatacenter-nested-0"},
	}}
	r, c := newReconciler(t, []Phase{p}, env)

	res := reconcile(t, r, env.Name)
	got := get(t, c, env.Name)

	// A Ready environment is re-checked, otherwise drift is never noticed.
	if res.RequeueAfter != pollInterval {
		t.Errorf("RequeueAfter = %v, want %v", res.RequeueAfter, pollInterval)
	}
	if p.callCount() != 1 {
		t.Errorf("phase called %d times, want 1", p.callCount())
	}
	if cond := condition(got, v1alpha1.ConditionReady); cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("Ready condition = %+v, want True", cond)
	}
	if cond := condition(got, v1alpha1.ConditionProgressing); cond == nil || cond.Status != metav1.ConditionFalse {
		t.Errorf("Progressing = %+v, want an explicit False", cond)
	}
	if got.Status.ObservedGeneration != got.Generation {
		t.Errorf("observedGeneration = %d, want %d", got.Status.ObservedGeneration, got.Generation)
	}
	if got.Status.LastSyncTime == nil {
		t.Error("lastSyncTime is nil")
	}
	if len(got.Status.Objects) != 1 || got.Status.Objects[0].Name != "cidatacenter-nested-0" {
		t.Errorf("status.objects = %+v", got.Status.Objects)
	}
	if got.Status.Topology.Hosts != 2 || got.Status.Topology.Datacenters != 1 {
		t.Errorf("status.topology = %+v, want 1 datacenter and 2 hosts", got.Status.Topology)
	}
}

// spec.lease is provenance: when it is set it is recorded in status.leaseRef, and
// when it is absent the environment reconciles exactly the same way.
func TestReconcileRecordsTheLeaseAsProvenance(t *testing.T) {
	withLease := newEnv()
	withLease.Spec.Lease = v1alpha1.LeaseReference{Name: "lease-1", Namespace: "vsphere-infra-helpers"}

	none := newEnv()
	none.Name = "ci-op-abc-2"
	none.Spec.Hosts = []v1alpha1.Host{{Name: "ci-op-abc-2-1", FailureDomain: "zone-1"}}

	p := &stubPhase{name: "media", done: true}
	r, c := newReconciler(t, []Phase{p}, withLease, none)

	reconcile(t, r, withLease.Name)
	reconcile(t, r, none.Name)

	got := get(t, c, withLease.Name)
	if got.Status.LeaseRef == nil || got.Status.LeaseRef.Name != "lease-1" ||
		got.Status.LeaseRef.Namespace != "vsphere-infra-helpers" {
		t.Errorf("status.leaseRef = %+v, want the lease the spec named", got.Status.LeaseRef)
	}
	if cond := condition(got, v1alpha1.ConditionReady); cond == nil || cond.Status != metav1.ConditionTrue {
		t.Errorf("Ready condition = %+v, want True with a lease", cond)
	}

	bare := get(t, c, none.Name)
	if bare.Status.LeaseRef != nil {
		t.Errorf("status.leaseRef = %+v for an environment with no lease", bare.Status.LeaseRef)
	}
	if cond := condition(bare, v1alpha1.ConditionReady); cond == nil || cond.Status != metav1.ConditionTrue {
		t.Errorf("Ready condition = %+v, want True without a lease", cond)
	}
}

func TestReconcileAddsFinalizer(t *testing.T) {
	env := newEnv()
	r, c := newReconciler(t, []Phase{&stubPhase{name: "p", done: true}}, env)

	reconcile(t, r, env.Name)
	got := get(t, c, env.Name)
	found := false
	for _, f := range got.Finalizers {
		if f == FinalizerName {
			found = true
		}
	}
	if !found {
		t.Fatalf("finalizer %q missing from %v", FinalizerName, got.Finalizers)
	}
}

func TestReconcileProgressingRequeues(t *testing.T) {
	env := newEnv()
	p := &stubPhase{name: "vm", done: false, requeue: 30 * time.Second}
	r, c := newReconciler(t, []Phase{p}, env)

	res := reconcile(t, r, env.Name)
	got := get(t, c, env.Name)

	if res.RequeueAfter != 30*time.Second {
		t.Errorf("RequeueAfter = %v, want 30s", res.RequeueAfter)
	}
	cond := condition(got, v1alpha1.ConditionProgressing)
	if cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("Progressing = %+v, want True", cond)
	}
	if cond.Reason != "vm" {
		t.Errorf("Progressing reason = %q, want the phase name %q", cond.Reason, "vm")
	}
	if ready := condition(got, v1alpha1.ConditionReady); ready != nil && ready.Status == metav1.ConditionTrue {
		t.Error("Ready is True while a phase is still progressing")
	}
}

// The stuck-Ready bug: a phase waiting on a named check must say which one, so
// status is never a bare "converging" (design §5.7, §14.4).
func TestReconcileNamesTheCheckAPhaseIsWaitingOn(t *testing.T) {
	env := newEnv()
	p := &stubPhase{
		name: "preflight", done: false, requeue: 30 * time.Second,
		reason: "OVFUnreachable", message: "preflight: media.esxi.ovfURL http://ova/esxi.ova: connection refused",
	}
	r, c := newReconciler(t, []Phase{p}, env)

	reconcile(t, r, env.Name)
	got := get(t, c, env.Name)

	cond := condition(got, v1alpha1.ConditionReady)
	if cond == nil || cond.Status != metav1.ConditionFalse {
		t.Fatalf("Ready = %+v, want False", cond)
	}
	if cond.Reason != "preflight/OVFUnreachable" {
		t.Errorf("Ready reason = %q, want preflight/OVFUnreachable", cond.Reason)
	}
	if cond.Message != p.message {
		t.Errorf("Ready message = %q, want the phase's own %q", cond.Message, p.message)
	}
}

// A named failure keeps its name in Degraded, so the reason CI reads is the
// check that failed and not a generic phase failure.
func TestReconcileNamesTheCheckThatFailed(t *testing.T) {
	env := newEnv()
	p := &stubPhase{
		name: "preflight", err: errors.New("preflight: media.esxi.ovfURL http://ova/esxi.ova returned 404"),
		reason: "OVFNotFound", message: "preflight: media.esxi.ovfURL http://ova/esxi.ova returned 404",
	}
	r, c := newReconciler(t, []Phase{p}, env)

	reconcile(t, r, env.Name)
	got := get(t, c, env.Name)

	cond := condition(got, v1alpha1.ConditionDegraded)
	if cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("Degraded = %+v, want True", cond)
	}
	if cond.Reason != "preflight/OVFNotFound" {
		t.Errorf("Degraded reason = %q, want preflight/OVFNotFound", cond.Reason)
	}
	if cond.Message != p.message {
		t.Errorf("Degraded message = %q, want the phase's own %q", cond.Message, p.message)
	}
}

// An expected phase failure is published, not returned. controller-runtime logs a
// returned error as "Reconciler error" with a Go stack trace, and warns when the
// Result is non-zero as well — exactly the noise that hid the real message in the
// pod. Routine failures (an unreachable OVA, a host still booting, a pending
// lease) must leave Reconcile with a plain requeue.
func TestReconcilePhaseFailureRequeuesWithoutAnError(t *testing.T) {
	env := newEnv()
	message := "preflight: media.esxi.ovfURL http://ova/esxi.ova: HEAD context deadline exceeded; GET dial tcp: connection refused"
	p := &stubPhase{name: "preflight", err: errors.New(message), reason: "OVFUnreachable", message: message}
	r, c := newReconciler(t, []Phase{p}, env)

	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{
		Namespace: env.Namespace, Name: env.Name,
	}})
	if err != nil {
		t.Fatalf("an expected phase failure returned an error: %v", err)
	}
	if res.RequeueAfter != blockRequeue {
		t.Fatalf("Result = %+v, want RequeueAfter %v and no error", res, blockRequeue)
	}

	got := get(t, c, env.Name)
	cond := condition(got, v1alpha1.ConditionDegraded)
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != "preflight/OVFUnreachable" {
		t.Fatalf("Degraded = %+v, want True with reason preflight/OVFUnreachable", cond)
	}
	if cond.Message != message {
		t.Errorf("Degraded message = %q, want %q", cond.Message, message)
	}
}

// The other half of the same contract: a status patch that fails is a genuine
// API error, so it is returned — but alone. A Result beside an error makes
// controller-runtime log "returned both a non-zero result and a non-nil error"
// and wheel in a stack trace, which is the noise being removed.
func TestReconcileReturnsNoResultBesideAnError(t *testing.T) {
	env := newEnv()
	s := newScheme(t)
	base := fake.NewClientBuilder().WithScheme(s).WithObjects(env).
		WithStatusSubresource(&v1alpha1.NestedEnvironment{}).Build()
	c := interceptor.NewClient(base, interceptor.Funcs{
		SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
			return errors.New("status patch refused")
		},
	})
	p := &stubPhase{name: "preflight", err: errors.New("ova 404"), reason: "OVFNotFound", message: "ova 404"}
	r := &Reconciler{
		Client: c,
		Scheme: s,
		Phases: []Phase{p},
		Clock:  func() time.Time { return time.Now() },
	}

	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{
		Namespace: env.Namespace, Name: env.Name,
	}})
	if err == nil {
		t.Fatal("a failed status patch was swallowed")
	}
	if res != (ctrl.Result{}) {
		t.Fatalf("Result = %+v beside an error %v, want the zero Result", res, err)
	}
}

func TestReconcileStopsAtFirstError(t *testing.T) {
	env := newEnv()
	first := &stubPhase{name: "first", done: true}
	broken := &stubPhase{name: "broken", err: errors.New("vCenter refused the session")}
	never := &stubPhase{name: "never", done: true}
	r, c := newReconciler(t, []Phase{first, broken, never}, env)

	reconcile(t, r, env.Name)
	got := get(t, c, env.Name)

	if never.callCount() != 0 {
		t.Errorf("phase after the failure was called %d times, want 0", never.callCount())
	}
	cond := condition(got, v1alpha1.ConditionDegraded)
	if cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("Degraded = %+v, want True", cond)
	}
	if cond.Message == "" {
		t.Error("Degraded has no message")
	}
	if cond.Reason != ReasonPhaseFailed {
		t.Errorf("Degraded reason = %q, want %q", cond.Reason, ReasonPhaseFailed)
	}
}

func TestReconcileInvalidSpecDegradesWithoutRunningPhases(t *testing.T) {
	env := newEnv()
	env.Spec.FailureDomains = nil // schema-valid in the fake client, semantically invalid
	p := &stubPhase{name: "p", done: true}
	r, c := newReconciler(t, []Phase{p}, env)

	reconcile(t, r, env.Name)
	got := get(t, c, env.Name)

	if p.callCount() != 0 {
		t.Errorf("phase ran on an invalid spec")
	}
	cond := condition(got, v1alpha1.ConditionDegraded)
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != ReasonInvalidSpec {
		t.Fatalf("Degraded = %+v, want reason %q", cond, ReasonInvalidSpec)
	}
}

// A target is where the VMs were built. Changing it later must not converge: the
// phases would clone a second set of VMs into the new inventory and leave the
// first behind, which is a leak no teardown path would find.
func TestReconcileRefusesAChangedDeploymentTarget(t *testing.T) {
	env := newEnv()
	built := env.Spec.DeploymentTarget.DeepCopy()
	built.ComputeCluster = "somewhere-else"
	env.Status.DeploymentTarget = built
	p := &stubPhase{name: "p", done: true}
	r, c := newReconciler(t, []Phase{p}, env)

	reconcile(t, r, env.Name)
	got := get(t, c, env.Name)

	if p.callCount() != 0 {
		t.Errorf("phase ran against a changed deployment target")
	}
	cond := condition(got, v1alpha1.ConditionDegraded)
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != ReasonInvalidSpec {
		t.Fatalf("Degraded = %+v, want reason %q", cond, ReasonInvalidSpec)
	}
	if !strings.Contains(cond.Message, "immutable") || !strings.Contains(cond.Message, "somewhere-else") {
		t.Errorf("message = %q, want it to name the immutability and the built cluster", cond.Message)
	}
}

func TestReconcileRecordsTheDeploymentTargetItBuilt(t *testing.T) {
	env := newEnv()
	r, c := newReconciler(t, []Phase{&stubPhase{name: "p", done: true}}, env)

	reconcile(t, r, env.Name)
	got := get(t, c, env.Name)

	if got.Status.DeploymentTarget == nil {
		t.Fatal("status.deploymentTarget is nil, want the target this pass built against")
	}
	if !equality.Semantic.DeepEqual(*got.Status.DeploymentTarget, got.Spec.DeploymentTarget) {
		t.Errorf("status.deploymentTarget = %+v, want %+v", *got.Status.DeploymentTarget, got.Spec.DeploymentTarget)
	}
}

func TestReconcileDeletionRunsTeardownInReverseOrder(t *testing.T) {
	env := newEnv()
	env.Finalizers = []string{FinalizerName}
	now := metav1.Now()
	env.DeletionTimestamp = &now
	first := &stubPhase{name: "a", done: true}
	second := &stubPhase{name: "b", done: true}
	r, c := newReconciler(t, []Phase{first, second}, env)

	reconcile(t, r, env.Name)

	if first.deletes != 1 || second.deletes != 1 {
		t.Errorf("deletes = %d/%d, want 1/1", first.deletes, second.deletes)
	}
	err := c.Get(context.Background(), types.NamespacedName{Namespace: "vsphere-infra-helpers", Name: env.Name}, &v1alpha1.NestedEnvironment{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("object still exists after teardown: %v", err)
	}
}

func TestReconcileDeletionBlockedKeepsFinalizer(t *testing.T) {
	env := newEnv()
	env.Finalizers = []string{FinalizerName}
	now := metav1.Now()
	env.DeletionTimestamp = &now
	p := &stubPhase{name: "fabric", delErr: errors.New("vCenter unreachable")}
	r, c := newReconciler(t, []Phase{p}, env)

	res := reconcile(t, r, env.Name)
	got := get(t, c, env.Name)

	if len(got.Finalizers) == 0 {
		t.Fatal("finalizer was removed while teardown was blocked")
	}
	cond := condition(got, v1alpha1.ConditionDegraded)
	if cond == nil || cond.Reason != v1alpha1.ReasonDeletingBlocked {
		t.Fatalf("Degraded = %+v, want reason %q", cond, v1alpha1.ReasonDeletingBlocked)
	}
	if res.RequeueAfter == 0 {
		t.Error("blocked teardown did not ask for a requeue")
	}
}

// Design §8: deleting the VMs through the hosting vCenter is what reclaims the
// capacity, so a refusal from a phase before them must not skip it — the failure is
// collected, every remaining phase still runs, and the condition names both what
// failed and what came back.
func TestReconcileDeletionKeepsReclaimingAfterAFabricFailure(t *testing.T) {
	env := newEnv()
	env.Finalizers = []string{FinalizerName}
	now := metav1.Now()
	env.DeletionTimestamp = &now
	reclaimed := &stubPhase{name: "vms", done: true}
	stuck := &stubPhase{name: "fabric", delErr: errors.New("delete hosts: wait for host 10.93.60.167: The operation is not allowed in the current state")}
	r, c := newReconciler(t, []Phase{reclaimed, stuck}, env)

	res := reconcile(t, r, env.Name)
	got := get(t, c, env.Name)

	if reclaimed.deletes != 1 {
		t.Errorf("vms deletes = %d, want 1: a failed fabric delete must not skip the reclaim", reclaimed.deletes)
	}
	if len(got.Finalizers) == 0 {
		t.Fatal("finalizer was removed while a phase failed")
	}
	cond := condition(got, v1alpha1.ConditionDegraded)
	if cond == nil || cond.Reason != v1alpha1.ReasonDeletingBlocked {
		t.Fatalf("Degraded = %+v, want reason %q", cond, v1alpha1.ReasonDeletingBlocked)
	}
	if !strings.Contains(cond.Message, "fabric: delete hosts: wait for host 10.93.60.167") {
		t.Errorf("Degraded message %q does not name what failed", cond.Message)
	}
	if !strings.Contains(cond.Message, "the VMs were reclaimed through the hosting vCenter") {
		t.Errorf("Degraded message %q does not say what was reclaimed", cond.Message)
	}
	if res.RequeueAfter == 0 {
		t.Error("a failed teardown did not ask for a requeue")
	}
}

// A teardown that could not run every phase must not release the finalizer as
// though the environment were clean. A skipped phase is not a failure — the VMs are
// still reclaimed — but the condition names what was skipped and where the rest
// of the work went (design §8).
func TestReconcileDeletionRecordsASkippedPhase(t *testing.T) {
	env := newEnv()
	env.Finalizers = []string{FinalizerName}
	now := metav1.Now()
	env.DeletionTimestamp = &now
	reclaimed := &stubPhase{name: "vms", done: true}
	skipped := &stubPhase{name: "fabric", delErr: &Skipped{Reason: "spec.deploymentTarget is empty"}}
	r, c := newReconciler(t, []Phase{reclaimed, skipped}, env)

	res := reconcile(t, r, env.Name)
	got := get(t, c, env.Name)

	if len(got.Finalizers) == 0 {
		t.Fatal("finalizer was removed even though teardown skipped a phase")
	}
	if reclaimed.deletes != 1 {
		t.Errorf("vms deletes = %d, want 1: a skipped phase must not stop the VM reclaim", reclaimed.deletes)
	}
	cond := condition(got, v1alpha1.ConditionDegraded)
	if cond == nil {
		t.Fatal("a skipped phase left no condition, so the remainder is invisible")
	}
	if !strings.Contains(cond.Message, "fabric skipped: spec.deploymentTarget is empty") {
		t.Errorf("Degraded message %q does not name what was skipped", cond.Message)
	}
	if !strings.Contains(cond.Message, "sweep's or a human's") {
		t.Errorf("Degraded message %q does not say who reclaims the remainder", cond.Message)
	}
	if res.RequeueAfter == 0 {
		t.Error("an incomplete teardown did not ask for a requeue")
	}
}

// The grace period still expires for an incomplete teardown: the object is not held
// forever, and the remainder is handed over as the log says it is.
func TestReconcileReleasesTheFinalizerAfterTheGracePeriod(t *testing.T) {
	env := newEnv()
	env.Finalizers = []string{FinalizerName}
	now := metav1.Now()
	env.DeletionTimestamp = &now
	// The block started longer ago than the grace period allows.
	env.Annotations = map[string]string{
		TeardownDeadlineAnnotation: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(-2 * teardownGrace).Format(time.RFC3339),
	}
	p := &stubPhase{name: "fabric", delErr: &Skipped{Reason: "spec.deploymentTarget is empty"}}
	r, c := newReconciler(t, []Phase{p}, env)

	reconcile(t, r, env.Name)

	err := c.Get(context.Background(), types.NamespacedName{Namespace: "vsphere-infra-helpers", Name: env.Name}, &v1alpha1.NestedEnvironment{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("object still exists after the grace period expired: %v", err)
	}
}

// A controller restart loses in-memory state; a CR left Progressing must be
// driven again rather than waiting for a resync (design §14.3).
func TestReconcileResumesAfterRestart(t *testing.T) {
	env := newEnv()
	env.Finalizers = []string{FinalizerName}
	env.Status.Conditions = []metav1.Condition{{
		Type: v1alpha1.ConditionProgressing, Status: metav1.ConditionTrue,
		Reason: "vm", Message: "waiting", LastTransitionTime: metav1.NewTime(time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)),
	}}
	p := &stubPhase{name: "vm", done: true}
	r, c := newReconciler(t, []Phase{p}, env)

	reconcile(t, r, env.Name)
	got := get(t, c, env.Name)

	if p.callCount() == 0 {
		t.Fatal("phases were not re-run after a restart")
	}
	if cond := condition(got, v1alpha1.ConditionReady); cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("Ready = %+v, want True after resume", cond)
	}
}

func TestReconcileMissingObjectIsNotAnError(t *testing.T) {
	r, _ := newReconciler(t, nil)
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{
		Namespace: "vsphere-infra-helpers", Name: "gone",
	}}); err != nil {
		t.Fatalf("Reconcile of a missing object returned %v, want nil", err)
	}
}

// Two environments must not share state: each gets its own derived names and
// its own status.
func TestReconcileTwoEnvironmentsAreIndependent(t *testing.T) {
	a := newEnv()
	b := newEnv()
	b.Name = "ci-op-abc-2"
	b.Spec.Hosts = []v1alpha1.Host{
		{Name: "ci-op-abc-2-1", FailureDomain: "zone-1"},
		{Name: "ci-op-abc-2-2", FailureDomain: "zone-1"},
		{Name: "ci-op-abc-2-3", FailureDomain: "zone-1"},
	}
	r, c := newReconciler(t, []Phase{&stubPhase{name: "p", done: true}}, a, b)

	reconcile(t, r, a.Name)
	reconcile(t, r, b.Name)

	ga, gb := get(t, c, a.Name), get(t, c, b.Name)
	if ga.Status.Topology.Hosts != 2 || gb.Status.Topology.Hosts != 3 {
		t.Fatalf("per-environment topology is wrong: a=%+v b=%+v (want 2 and 3 hosts)",
			ga.Status.Topology, gb.Status.Topology)
	}
	if ga.Status.ObservedGeneration != ga.Generation || gb.Status.ObservedGeneration != gb.Generation {
		t.Fatalf("observedGeneration not per environment: a=%d/%d b=%d/%d",
			ga.Status.ObservedGeneration, ga.Generation, gb.Status.ObservedGeneration, gb.Generation)
	}
}

func TestReconcileRequeueAfterIsTheMinimum(t *testing.T) {
	env := newEnv()
	r, _ := newReconciler(t, []Phase{
		&stubPhase{name: "a", done: true, requeue: 90 * time.Second},
		&stubPhase{name: "b", done: true, requeue: 30 * time.Second},
	}, env)
	res := reconcile(t, r, env.Name)
	if res.RequeueAfter != 30*time.Second {
		t.Errorf("RequeueAfter = %v, want the minimum 30s", res.RequeueAfter)
	}
}

// A phase that never finishes must not leave the environment Progressing
// forever: spec.timeoutSeconds is the whole-environment budget (§14.4).
func TestReconcileTimeoutDegrades(t *testing.T) {
	env := newEnv()
	env.CreationTimestamp = metav1.NewTime(time.Date(2025, 12, 31, 0, 0, 0, 0, time.UTC)) // > 5400s before the clock
	p := &stubPhase{name: "vm", done: false, requeue: 30 * time.Second}
	r, c := newReconciler(t, []Phase{p}, env)

	reconcile(t, r, env.Name)
	got := get(t, c, env.Name)

	cond := condition(got, v1alpha1.ConditionDegraded)
	if cond == nil || cond.Reason != v1alpha1.ReasonTimeout {
		t.Fatalf("Degraded = %+v, want reason %q", cond, v1alpha1.ReasonTimeout)
	}
	if p.callCount() != 0 {
		t.Errorf("phases ran past the deadline (%d calls)", p.callCount())
	}
	if cond := condition(got, v1alpha1.ConditionReady); cond == nil || cond.Status != metav1.ConditionFalse {
		t.Errorf("Ready = %+v, want False", cond)
	}
}

// An invalid spec never talked to vSphere, so it must not claim it did.
func TestReconcileInvalidSpecDoesNotTouchLastSync(t *testing.T) {
	env := newEnv()
	env.Spec.FailureDomains = nil
	r, c := newReconciler(t, []Phase{&stubPhase{name: "p", done: true}}, env)

	reconcile(t, r, env.Name)
	if got := get(t, c, env.Name); got.Status.LastSyncTime != nil {
		t.Errorf("LastSyncTime = %v on a spec that never reached vSphere", got.Status.LastSyncTime)
	}
}

// Blocked teardown must not keep advertising Ready.
func TestReconcileBlockedTeardownClearsReady(t *testing.T) {
	env := newEnv()
	env.Finalizers = []string{FinalizerName}
	now := metav1.Now()
	env.DeletionTimestamp = &now
	env.Status.Conditions = []metav1.Condition{
		{Type: v1alpha1.ConditionReady, Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonProvisioned},
	}
	p := &stubPhase{name: "fabric", delErr: errors.New("vCenter unreachable")}
	r, c := newReconciler(t, []Phase{p}, env)

	reconcile(t, r, env.Name)
	got := get(t, c, env.Name)

	if cond := condition(got, v1alpha1.ConditionReady); cond == nil || cond.Status != metav1.ConditionFalse {
		t.Fatalf("Ready = %+v while teardown is blocked; want False", cond)
	}
	if _, ok := got.Annotations[TeardownDeadlineAnnotation]; !ok {
		t.Error("teardown block start was not recorded, so the grace period can never expire")
	}
}

// Teardown is retried after a failed finalizer write, so phases must tolerate
// being deleted twice.
func TestTeardownIsIdempotent(t *testing.T) {
	env := newEnv()
	env.Finalizers = []string{FinalizerName}
	now := metav1.Now()
	env.DeletionTimestamp = &now
	p := &stubPhase{name: "a", done: true}
	r, _ := newReconciler(t, []Phase{p}, env)

	reconcile(t, r, env.Name) // removes the finalizer and the object
	// A second call on a gone object is a no-op, which is the production path
	// when the first status patch succeeded but the response was lost.
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{
		Namespace: "vsphere-infra-helpers", Name: env.Name,
	}}); err != nil {
		t.Fatalf("second teardown reconcile: %v", err)
	}
	if p.deletes != 1 {
		t.Errorf("Delete ran %d times, want 1", p.deletes)
	}
}

// When every phase completes, status.objects is pruned to what this pass
// observed, so a VM deleted in vSphere stops being reported.
func TestReconcilePrunesStaleObjects(t *testing.T) {
	env := newEnv()
	env.Finalizers = []string{FinalizerName}
	env.Status.Objects = []v1alpha1.ObservedObject{{Kind: "VirtualMachine", Name: "gone-1"}}
	p := &stubPhase{name: "vm", done: true, objects: []v1alpha1.ObservedObject{
		{Kind: "VirtualMachine", Name: "present-1"},
	}}
	r, c := newReconciler(t, []Phase{p}, env)

	reconcile(t, r, env.Name)
	got := get(t, c, env.Name)

	names := []string{}
	for _, o := range got.Status.Objects {
		names = append(names, o.Name)
	}
	if len(names) != 1 || names[0] != "present-1" {
		t.Fatalf("status.objects = %v, want only present-1", names)
	}
}

// A partial pass keeps the entries the phases that did not run still own.
func TestReconcileKeepsObjectsOnPartialPass(t *testing.T) {
	env := newEnv()
	env.Finalizers = []string{FinalizerName}
	env.Status.Objects = []v1alpha1.ObservedObject{{Kind: "Datacenter", Name: "kept-0"}}
	p := &stubPhase{name: "vm", done: false, objects: []v1alpha1.ObservedObject{
		{Kind: "VirtualMachine", Name: "vm-1"},
	}}
	r, c := newReconciler(t, []Phase{p}, env)

	reconcile(t, r, env.Name)
	got := get(t, c, env.Name)

	if len(got.Status.Objects) != 2 {
		t.Fatalf("status.objects = %+v, want the previous datacenter and the new VM", got.Status.Objects)
	}
}

// A Ready environment must not turn into a Timeout failure just because the
// clock moved past creation+timeoutSeconds: the budget bounds convergence, not
// uptime. (Regression: the timeout check originally ran on every pass.)
func TestReadyEnvironmentDoesNotTimeOut(t *testing.T) {
	env := newEnv()
	env.Finalizers = []string{FinalizerName}
	env.CreationTimestamp = metav1.NewTime(time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)) // long past
	env.Status.Conditions = []metav1.Condition{
		{Type: v1alpha1.ConditionReady, Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonProvisioned},
	}
	p := &stubPhase{name: "vm", done: true}
	r, c := newReconciler(t, []Phase{p}, env)

	res := reconcile(t, r, env.Name)
	got := get(t, c, env.Name)

	if cond := condition(got, v1alpha1.ConditionDegraded); cond != nil && cond.Reason == v1alpha1.ReasonTimeout {
		t.Fatalf("a Ready environment was degraded to Timeout")
	}
	if cond := condition(got, v1alpha1.ConditionReady); cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("Ready = %+v, want True", cond)
	}
	if res.RequeueAfter != pollInterval {
		t.Errorf("RequeueAfter = %v, want the poll interval", res.RequeueAfter)
	}
}

// The timeout path never talked to vSphere, so it must not refresh LastSyncTime.
func TestTimeoutDoesNotClaimAVCenterSync(t *testing.T) {
	env := newEnv()
	env.CreationTimestamp = metav1.NewTime(time.Date(2025, 12, 31, 0, 0, 0, 0, time.UTC))
	p := &stubPhase{name: "vm", done: false, requeue: 30 * time.Second}
	r, c := newReconciler(t, []Phase{p}, env)

	reconcile(t, r, env.Name)
	if got := get(t, c, env.Name); got.Status.LastSyncTime != nil {
		t.Errorf("LastSyncTime = %v on a path that never reached vSphere", got.Status.LastSyncTime)
	}
}

// Teardown is retried after a blocked pass, so every phase's Delete must be
// idempotent. A phase that fails once and then succeeds must see Delete twice.
func TestTeardownRetryReachesDeleteAgain(t *testing.T) {
	env := newEnv()
	env.Finalizers = []string{FinalizerName}
	now := metav1.Now()
	env.DeletionTimestamp = &now
	p := &flakyDeletePhase{name: "a", failures: 1}
	r, c := newReconciler(t, []Phase{p}, env)

	// First pass: teardown blocked, finalizer kept.
	reconcile(t, r, env.Name)
	if got := get(t, c, env.Name); len(got.Finalizers) == 0 {
		t.Fatal("finalizer removed while teardown was blocked")
	}
	// Second pass: teardown succeeds and the object goes.
	reconcile(t, r, env.Name)
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "vsphere-infra-helpers", Name: env.Name},
		&v1alpha1.NestedEnvironment{}); !apierrors.IsNotFound(err) {
		t.Fatalf("object still exists after the retry: %v", err)
	}
	if p.deletes != 2 {
		t.Errorf("Delete ran %d times, want 2 (once blocked, once succeeding)", p.deletes)
	}
}

// flakyDeletePhase fails its Delete a fixed number of times, then succeeds.
type flakyDeletePhase struct {
	name     string
	failures int
	deletes  int
}

func (f *flakyDeletePhase) Name() string { return f.name }

func (f *flakyDeletePhase) Reconcile(context.Context, *v1alpha1.NestedEnvironment, *platform.Topology) (Result, error) {
	return Result{Done: true}, nil
}

func (f *flakyDeletePhase) Delete(context.Context, *v1alpha1.NestedEnvironment, *DeleteScope) error {
	f.deletes++
	if f.deletes <= f.failures {
		return errors.New("vCenter unreachable")
	}
	return nil
}

// A phase that fails must not throw away what the phases before it observed in the
// same pass: the stale object then keeps an address (or an object) it no longer
// has, and the phases behind it act on it forever.
func TestReconcileFailedPhaseKeepsEarlierObservations(t *testing.T) {
	env := newEnv()
	host := &stubPhase{name: "vms", done: true, objects: []v1alpha1.ObservedObject{
		{Kind: "VirtualMachine", Name: "np-test-1-1"},
	}}
	failing := &stubPhase{name: "fabric", err: errors.New("datastores: no host")}
	r, c := newReconciler(t, []Phase{host, failing}, env)

	reconcile(t, r, env.Name)
	got := get(t, c, env.Name)

	found := false
	for _, o := range got.Status.Objects {
		if o.Kind == "VirtualMachine" && o.Name == "np-test-1-1" {
			found = true
		}
	}
	if !found {
		t.Errorf("status.objects lost the host the vms phase observed this pass: %+v", got.Status.Objects)
	}
	if cond := condition(got, "Degraded"); cond == nil || cond.Status != metav1.ConditionTrue {
		t.Error("a failing phase did not degrade the environment")
	}
}

// A restart must not strand a Progressing environment: the in-memory
// RequeueAfter dies with the pod, so the next poll time is persisted on each
// object and cleared when the environment converges (design §14.3).
func TestReconcilePersistsTheNextPollDeadline(t *testing.T) {
	env := newEnv()
	p := &stubPhase{name: "vm", done: false, requeue: 30 * time.Second, objects: []v1alpha1.ObservedObject{
		{Kind: "VirtualMachine", Name: "ci-op-abc-1-1"},
	}}
	r, c := newReconciler(t, []Phase{p}, env)

	reconcile(t, r, env.Name)
	got := get(t, c, env.Name)
	if len(got.Status.Objects) != 1 {
		t.Fatalf("objects = %+v, want the one the phase reported", got.Status.Objects)
	}
	d := got.Status.Objects[0].Deadline
	if d == nil {
		t.Fatal("a waiting object carries no next-poll deadline")
	}
	// The reconciler clock is fixed at 2026-01-01T00:00:00Z; 30s requeue.
	want := time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC)
	if !d.Time.Equal(want) {
		t.Errorf("deadline = %s, want %s", d.Time.Format(time.RFC3339), want.Format(time.RFC3339))
	}

	// A converged pass waits on nothing, so the deadline is cleared.
	p.mu.Lock()
	p.done = true
	p.mu.Unlock()
	reconcile(t, r, env.Name)
	got = get(t, c, env.Name)
	for i, o := range got.Status.Objects {
		if o.Deadline != nil {
			t.Errorf("object %d still carries a deadline after the environment converged", i)
		}
	}
}

// A degraded environment requeues too, so its objects carry the deadline of
// that retry; after a restart the re-list must be able to see it (design §14.3).
func TestReconcileDegradedPersistsTheRetryDeadline(t *testing.T) {
	env := newEnv()
	p := &stubPhase{name: "vm", done: true, err: errors.New("vCenter unreachable"), objects: []v1alpha1.ObservedObject{
		{Kind: "VirtualMachine", Name: "ci-op-abc-1-1"},
	}}
	r, c := newReconciler(t, []Phase{p}, env)

	reconcile(t, r, env.Name)
	got := get(t, c, env.Name)
	d := got.Status.Objects[0].Deadline
	if d == nil {
		t.Fatal("a degraded environment's object carries no retry deadline")
	}
	want := time.Date(2026, 1, 1, 0, 2, 0, 0, time.UTC) // fixed clock + blockRequeue (2m)
	if !d.Time.Equal(want) {
		t.Errorf("deadline = %s, want %s", d.Time.Format(time.RFC3339), want.Format(time.RFC3339))
	}
}

// The startup re-list enqueues every environment, whatever its state: a
// restart loses every in-memory requeue, so Progressing ones would sit
// untouched until the resync, a deleting one would never be finalized (its
// deletion event was consumed by the previous pod), and a Ready one would
// never re-arm its drift poll (design §14.3, §14.9).
func TestStartupRelistRequeuesEveryEnvironment(t *testing.T) {
	progressing := newEnv()
	ready := newEnv()
	ready.Name = "ready-env"
	ready.Status.Conditions = []metav1.Condition{{
		Type: v1alpha1.ConditionReady, Status: metav1.ConditionTrue,
		Reason: v1alpha1.ReasonProvisioned, LastTransitionTime: metav1.Now(),
	}}
	deleting := newEnv()
	deleting.Name = "deleting-env"
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	deleting.Finalizers = []string{FinalizerName}

	r, _ := newReconciler(t, []Phase{&stubPhase{name: "p", done: true}}, progressing, ready, deleting)
	q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[ctrl.Request]())

	if err := r.startupRelist(context.Background(), q); err != nil {
		t.Fatalf("startupRelist: %v", err)
	}
	if got := q.Len(); got != 3 {
		t.Fatalf("queue holds %d requests, want all three environments", got)
	}
	seen := map[string]bool{}
	for range 3 {
		item, _ := q.Get()
		seen[item.Name] = true
	}
	for _, name := range []string{progressing.Name, ready.Name, deleting.Name} {
		if !seen[name] {
			t.Errorf("%q was not requeued after restart", name)
		}
	}
}

// The flip that starts deletion must reach the reconciler at once:
// GenerationChangedPredicate drops it (deletionTimestamp is not a generation
// change), which is what made teardown wait on the next requeue.
func TestDeletionStartedPredicate(t *testing.T) {
	now := metav1.Now()
	deleting := newEnv()
	deleting.DeletionTimestamp = &now

	if !deletionStarted(event.UpdateEvent{ObjectOld: newEnv(), ObjectNew: deleting}) {
		t.Error("the deletionTimestamp flip did not pass the predicate")
	}
	if deletionStarted(event.UpdateEvent{ObjectOld: newEnv(), ObjectNew: newEnv()}) {
		t.Error("an ordinary update passed the deletion predicate")
	}
	if deletionStarted(event.UpdateEvent{ObjectOld: deleting, ObjectNew: deleting}) {
		t.Error("a deletion already in progress passed again")
	}
}

// The deadline annotation holds the moment the finalizer may be released, not the
// moment the block started. Storing the start made the second pass recompute a
// start of now-30m and release at once, two minutes in, instead of after the grace
// period (design §14.5).
func TestTeardownGracePeriodIsMeasuredFromTheFirstBlockedPass(t *testing.T) {
	env := newEnv()
	env.Finalizers = []string{FinalizerName}
	now := metav1.Now()
	env.DeletionTimestamp = &now
	p := &stubPhase{name: "fabric", delErr: errors.New("vCenter unreachable")}

	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var releasing *v1alpha1.NestedEnvironment
	s := newScheme(t)
	base := fake.NewClientBuilder().WithScheme(s).WithObjects(env).
		WithStatusSubresource(&v1alpha1.NestedEnvironment{}).Build()
	c := interceptor.NewClient(base, interceptor.Funcs{
		Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if e, ok := obj.(*v1alpha1.NestedEnvironment); ok && len(e.Finalizers) == 0 {
				releasing = e.DeepCopy()
			}
			return cl.Patch(ctx, obj, patch, opts...)
		},
	})
	r := &Reconciler{Client: c, Scheme: s, Phases: []Phase{p}, Clock: func() time.Time { return clock }}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: env.Namespace, Name: env.Name}}

	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("first blocked pass: %v", err)
	}
	got := get(t, c, env.Name)
	want := clock.Add(teardownGrace).Format(time.RFC3339)
	if v := got.Annotations[TeardownDeadlineAnnotation]; v != want {
		t.Fatalf("annotation = %q, want the deadline %q", v, want)
	}
	if len(got.Finalizers) == 0 {
		t.Fatal("finalizer released on the first blocked pass")
	}

	// Two minutes in the grace period has not run out; the old math expired here.
	clock = clock.Add(2 * time.Minute)
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("second blocked pass: %v", err)
	}
	if got := get(t, c, env.Name); len(got.Finalizers) == 0 {
		t.Fatalf("finalizer released after %v, want it held until the %v grace period", 2*time.Minute, teardownGrace)
	}

	clock = clock.Add(29 * time.Minute) // T0 + 31m
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("pass past the grace period: %v", err)
	}
	if releasing == nil {
		t.Fatal("the finalizer was never released after the grace period")
	}
	if v, ok := releasing.Annotations[TeardownDeadlineAnnotation]; ok {
		t.Errorf("annotation %q survived the release", v)
	}
	if err := c.Get(context.Background(), req.NamespacedName, &v1alpha1.NestedEnvironment{}); !apierrors.IsNotFound(err) {
		t.Fatalf("object still exists after the grace period: %v", err)
	}
}

// A fabric delete runs inside the nested vCenter. Once the vcenter phase has
// destroyed that appliance and the vms phase has destroyed the hosts, retrying
// fabric can only fail against a dead address, so it must not hold the finalizer
// for the whole grace period.
func TestTeardownReleasesTheFinalizerWhenOnlyFabricFailed(t *testing.T) {
	env := newEnv()
	env.Finalizers = []string{FinalizerName}
	now := metav1.Now()
	env.DeletionTimestamp = &now
	fabric := &stubPhase{name: "fabric", delErr: errors.New("nested vCenter unreachable")}
	vcenter := &stubPhase{name: "vcenter", done: true}
	vms := &stubPhase{name: "vms", done: true}
	r, c := newReconciler(t, []Phase{fabric, vcenter, vms}, env)

	res := reconcile(t, r, env.Name)

	for _, p := range []*stubPhase{fabric, vcenter, vms} {
		if p.deletes != 1 {
			t.Errorf("%s deletes = %d, want 1", p.name, p.deletes)
		}
	}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: env.Namespace, Name: env.Name},
		&v1alpha1.NestedEnvironment{}); !apierrors.IsNotFound(err) {
		t.Fatalf("finalizer held for a fabric-only failure: %v", err)
	}
	if res.RequeueAfter != 0 {
		t.Errorf("RequeueAfter = %v, want no requeue for a finished teardown", res.RequeueAfter)
	}
}

// The exception is fabric-only. A vcenter or vms failure leaves the appliance or a
// host unconfirmed, so teardown still blocks until the grace period expires.
func TestTeardownStillBlocksWhenTheApplianceOrItsHostsFailed(t *testing.T) {
	for _, failing := range []string{"vcenter", "vms"} {
		t.Run(failing, func(t *testing.T) {
			env := newEnv()
			env.Finalizers = []string{FinalizerName}
			now := metav1.Now()
			env.DeletionTimestamp = &now
			fabric := &stubPhase{name: "fabric"}
			vcenter := &stubPhase{name: "vcenter"}
			vms := &stubPhase{name: "vms"}
			for _, p := range []*stubPhase{fabric, vcenter, vms} {
				if p.name == failing {
					p.delErr = errors.New("vCenter refused the delete")
				}
			}
			r, c := newReconciler(t, []Phase{fabric, vcenter, vms}, env)

			reconcile(t, r, env.Name)
			got := get(t, c, env.Name)

			if len(got.Finalizers) == 0 {
				t.Fatalf("finalizer released while %s failed", failing)
			}
			if cond := condition(got, v1alpha1.ConditionDegraded); cond == nil || cond.Reason != v1alpha1.ReasonDeletingBlocked {
				t.Fatalf("Degraded = %+v, want reason %q", cond, v1alpha1.ReasonDeletingBlocked)
			}
			if v := got.Annotations[TeardownDeadlineAnnotation]; v == "" {
				t.Error("teardown deadline was not stamped, so the grace period can never expire")
			}
		})
	}
}

// A pass can outlive its convergence deadline, which leaves the reconcile context
// canceled when the failure is published. The status patch runs on its own context
// so that failure still reaches the object instead of dying with the deadline.
func TestStatusIsPublishedWithACanceledPassContext(t *testing.T) {
	env := newEnv()
	s := newScheme(t)
	base := fake.NewClientBuilder().WithScheme(s).WithObjects(env).
		WithStatusSubresource(&v1alpha1.NestedEnvironment{}).Build()
	// A real API client refuses a canceled context; the fake one does not, so the
	// refusal is emulated.
	c := interceptor.NewClient(base, interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, cl client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			return cl.Status().Patch(ctx, obj, patch, opts...)
		},
	})
	p := &stubPhase{name: "preflight", err: errors.New("ova 404"), reason: "OVFNotFound", message: "ova 404"}
	r := &Reconciler{
		Client: c,
		Scheme: s,
		Phases: []Phase{p},
		Clock:  func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) },
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the pass outlived its convergence deadline

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{
		Namespace: env.Namespace, Name: env.Name,
	}}); err != nil {
		t.Fatalf("a canceled pass failed to publish its status: %v", err)
	}
	got := get(t, c, env.Name)
	if cond := condition(got, v1alpha1.ConditionDegraded); cond == nil || cond.Status != metav1.ConditionTrue ||
		cond.Reason != "preflight/OVFNotFound" {
		t.Fatalf("Degraded = %+v, want True with reason preflight/OVFNotFound", cond)
	}
}
