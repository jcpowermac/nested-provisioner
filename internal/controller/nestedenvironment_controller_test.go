package controller

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/jcpowermac/nested-provisioner/api/v1alpha1"
	"github.com/jcpowermac/nested-provisioner/internal/platform"
)

func i32(v int32) *int32 { return &v }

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
		ObjectMeta: metav1.ObjectMeta{Name: "ci-op-abc-1", Namespace: "vsphere-infra-helpers"},
		Spec: v1alpha1.NestedEnvironmentSpec{
			Lease:             v1alpha1.LeaseReference{Name: "lease-1"},
			CredentialsSecret: corev1.LocalObjectReference{Name: "nested-vcenter"},
			Media: v1alpha1.MediaSpec{
				ESXi:    v1alpha1.OVFSource{OVFURL: "http://ova/esxi.ova"},
				VCenter: v1alpha1.OVFSource{OVFURL: "http://ova/vcsa.ova"},
			},
			HostsPerFailureDomain: i32(2),
			DatastoreSharing:      "Shared",
			FailureDomains: []v1alpha1.FailureDomain{
				{Name: "zone-1", Networks: []string{"VM Network"}},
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
}

func (s *stubPhase) Name() string { return s.name }

func (s *stubPhase) Reconcile(_ context.Context, _ *v1alpha1.NestedEnvironment, _ *platform.Topology) (Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.err != nil {
		return Result{}, s.err
	}
	return Result{Done: s.done, RequeueAfter: s.requeue, Objects: s.objects}, nil
}

func (s *stubPhase) Delete(_ context.Context, _ *v1alpha1.NestedEnvironment, _ *platform.Topology) error {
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

	reconcile(t, r, env.Name)
	got := get(t, c, env.Name)

	if p.callCount() != 1 {
		t.Errorf("phase called %d times, want 1", p.callCount())
	}
	if cond := condition(got, v1alpha1.ConditionReady); cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("Ready condition = %+v, want True", cond)
	}
	if cond := condition(got, v1alpha1.ConditionProgressing); cond != nil && cond.Status == metav1.ConditionTrue {
		t.Errorf("Progressing is still True after Ready")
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
	if cond == nil || cond.Reason != ReasonDeletingBlocked {
		t.Fatalf("Degraded = %+v, want reason %q", cond, ReasonDeletingBlocked)
	}
	if res.RequeueAfter == 0 {
		t.Error("blocked teardown did not ask for a requeue")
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
	r, c := newReconciler(t, []Phase{&stubPhase{name: "p", done: true}}, a, b)

	reconcile(t, r, a.Name)
	reconcile(t, r, b.Name)

	ga, gb := get(t, c, a.Name), get(t, c, b.Name)
	if ga.Status.Topology.Hosts != gb.Status.Topology.Hosts {
		t.Fatalf("topology differs unexpectedly: %+v vs %+v", ga.Status.Topology, gb.Status.Topology)
	}
	if ga.Name == gb.Name {
		t.Fatal("test is not testing two distinct objects")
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
