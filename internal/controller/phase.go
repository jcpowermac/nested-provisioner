package controller

import (
	"context"
	"fmt"
	"sort"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/api/meta"

	"github.com/jcpowermac/nested-provisioner/api/v1alpha1"
	"github.com/jcpowermac/nested-provisioner/internal/platform"
)

// FinalizerName holds an environment in place until its teardown has run.
const FinalizerName = "nested.openshift.io/finalizer"

// Reasons the reconciler itself produces. Phase failures carry the phase name
// so CI can tell "the VM never got an IP" from "vCenter said no".
const (
	ReasonInvalidSpec     = "InvalidSpec"
	ReasonPhaseFailed     = "PhaseFailed"
	ReasonDeletingBlocked = "DeletingBlocked"
)

// Result is what a phase reports back. A phase converges as much as it can and
// returns; it never blocks waiting for vSphere (design §5.6, §14.1).
type Result struct {
	// Done is true when this phase has nothing left to converge.
	Done bool
	// RequeueAfter asks to be called again, for phases that are waiting on
	// something (a guest IP, a task). Zero means "no opinion".
	RequeueAfter time.Duration
	// Objects is the observed state of the vSphere objects this phase owns,
	// folded into status.objects.
	Objects []v1alpha1.ObservedObject
}

// Phase is one ordered unit of convergence.
type Phase interface {
	// Name is stable and user visible: it appears as a condition reason.
	Name() string
	// Reconcile converges the phase. It must be idempotent and must not block.
	Reconcile(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) (Result, error)
	// Delete removes what this phase created, in whatever order the phase
	// needs. Deletion is driven by the finalizer, not by a caller.
	Delete(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) error
}

// setCondition updates or inserts a condition, preserving lastTransitionTime
// when the status has not changed.
func setCondition(env *v1alpha1.NestedEnvironment, cond metav1.Condition) {
	if cond.LastTransitionTime.IsZero() {
		cond.LastTransitionTime = metav1.Now()
	}
	meta.SetStatusCondition(&env.Status.Conditions, cond)
}

// objectIndex merges observed objects by kind+name, keeping the list stable so
// status does not churn between reconciles.
func objectIndex(env *v1alpha1.NestedEnvironment, objects []v1alpha1.ObservedObject) []v1alpha1.ObservedObject {
	if len(objects) == 0 {
		return env.Status.Objects
	}
	merged := map[string]v1alpha1.ObservedObject{}
	for _, o := range env.Status.Objects {
		merged[o.Kind+"/"+o.Name] = o
	}
	for _, o := range objects {
		merged[o.Kind+"/"+o.Name] = o
	}
	keys := make([]string, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]v1alpha1.ObservedObject, 0, len(keys))
	for _, k := range keys {
		out = append(out, merged[k])
	}
	return out
}

// minimumRequeue returns the smallest non-zero requeue the phases asked for.
func minimumRequeue(results []Result) time.Duration {
	var min time.Duration
	for _, r := range results {
		if r.RequeueAfter > 0 && (min == 0 || r.RequeueAfter < min) {
			min = r.RequeueAfter
		}
	}
	return min
}

func (r *Reconciler) now() time.Time {
	if r.Clock != nil {
		return r.Clock()
	}
	return time.Now()
}

func phaseNames(phases []Phase) string {
	names := make([]string, 0, len(phases))
	for _, p := range phases {
		names = append(names, p.Name())
	}
	return fmt.Sprint(names)
}
