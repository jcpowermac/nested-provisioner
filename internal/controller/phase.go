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
	"fmt"
	"sort"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/jcpowermac/nested-provisioner/api/v1alpha1"
	"github.com/jcpowermac/nested-provisioner/internal/platform"
)

// ConditionProvisioned is sticky: it records that the environment reached Ready
// at least once, so the convergence timeout cannot re-arm after a blip.
const ConditionProvisioned = "Provisioned"

// FinalizerName holds an environment in place until its teardown has run.
const FinalizerName = "nested.openshift.io/finalizer"

// OwnerLabel is written on every vSphere object this operator creates, and is
// the only thing teardown trusts.
const OwnerLabel = "nested.openshift.io/owner"

// JobNamespaceLabel is the ci-op namespace the submitting step sets on the CR. It
// is copied onto every VM so the sweep can prove that namespace is gone
// (design §14.6).
const JobNamespaceLabel = "nested.openshift.io/job-namespace"

// vmPhaseName is the phase whose delete is the capacity reclaim: it destroys the
// VMs through the hosting vCenter (design §8). It is named here rather than
// imported because the vms package imports this one.
const vmPhaseName = "vms"

// TeardownDeadlineAnnotation is stamped on the object the first time teardown is
// blocked. Past it the finalizer is released and the label sweep takes over, so
// an unreachable vCenter can never wedge a namespace (design §14.5).
const TeardownDeadlineAnnotation = "nested.openshift.io/teardown-deadline"

const (
	// pollInterval is how often a Ready environment is re-checked. Without it a
	// controller has no way to notice drift or a deleted VM.
	pollInterval = 5 * time.Minute
	// blockRequeue is how long a failed or blocked environment waits.
	blockRequeue = 2 * time.Minute
	// teardownGrace is how long teardown may stay blocked before the finalizer
	// is released to the sweep.
	teardownGrace = 30 * time.Minute
	// defaultTimeoutSeconds mirrors the CRD default, for objects created before
	// defaulting ran.
	defaultTimeoutSeconds = 5400
)

// Reasons the reconciler itself produces. Phase failures carry the phase name so
// CI can tell "the VM never got an IP" from "vCenter said no".
const (
	ReasonInvalidSpec = "InvalidSpec"
	ReasonPhaseFailed = "PhaseFailed"
)

// Result is what a phase reports back. A phase converges as much as it can and
// returns; it never blocks waiting for vSphere (design §5.6, §14.1).
type Result struct {
	// Done is true when this phase has nothing left to converge.
	Done bool
	// RequeueAfter asks to be called again, for phases waiting on something
	// (a guest IP, a task). Zero means "no opinion".
	RequeueAfter time.Duration
	// Reason names the check this phase is waiting on, or the one that failed,
	// and becomes "<phase>/<Reason>" in status. Empty leaves status saying only
	// "<phase> is converging", which is the state a stuck phase must not be in.
	Reason string
	// Message is the sentence CI reads when Reason is set: which URL, which
	// object, and what it answered.
	Message string
	// Objects is the observed state of the vSphere objects this phase owns,
	// folded into status.objects.
	Objects []v1alpha1.ObservedObject
	// VCenter, when set, becomes status.vcenter. It is a separate channel
	// because it is what the CI step copies out of status, and because only the
	// vcenter phase can produce it.
	VCenter *v1alpha1.ObservedVCenter
}

// DeleteScope is what teardown needs. Topology may be nil when the spec is
// invalid; deletion then works from the environment name and OwnerLabel alone,
// which is the reason a bad spec can never make an object undeletable.
type DeleteScope struct {
	Environment string
	OwnerLabel  string
	Topology    *platform.Topology
}

// Targetless reports whether the spec names no hosting vCenter: an environment
// created before spec.deploymentTarget existed. Teardown must still reclaim its
// VMs, which it does by name and owner annotation through the hosting vCenter the
// credential Secret names, never from what the CR still says (design §8).
func Targetless(env *v1alpha1.NestedEnvironment) bool {
	return strings.TrimSpace(env.Spec.DeploymentTarget.Server) == ""
}

// Skipped is what a phase returns from Delete when it cannot run and why: the
// environment predates the field the phase places from. It is not a failure — the
// remaining phases still run, so the VMs are still reclaimed — but it is a
// remainder, and teardown records it in status rather than releasing the
// finalizer as though the environment were clean.
type Skipped struct{ Reason string }

func (s *Skipped) Error() string { return s.Reason }

// Phase is one ordered unit of convergence.
type Phase interface {
	// Name is stable and user visible: it appears as a condition reason.
	Name() string
	// Reconcile converges the phase. It must be idempotent and must not block.
	Reconcile(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) (Result, error)
	// Delete removes what this phase created. It must be idempotent: a retried
	// teardown, or a teardown after a partial one, is normal.
	Delete(ctx context.Context, env *v1alpha1.NestedEnvironment, scope *DeleteScope) error
}

// setCondition updates or inserts a condition, preserving lastTransitionTime
// when the status has not changed.
func setCondition(env *v1alpha1.NestedEnvironment, cond metav1.Condition) {
	if cond.LastTransitionTime.IsZero() {
		cond.LastTransitionTime = metav1.Now()
	}
	meta.SetStatusCondition(&env.Status.Conditions, cond)
}

// reasonOf is the status reason a phase's report produces: the phase name alone
// when the phase has nothing more specific to say, "<phase>/<check>" when it
// names the check it is waiting on or the one that failed.
func reasonOf(phase Phase, res Result) string {
	if res.Reason == "" {
		return phase.Name()
	}
	return phase.Name() + "/" + res.Reason
}

// errorReason leaves an unnamed failure as <PhaseFailed>, so a phase that does
// not name its checks keeps the reason it always had.
func errorReason(phase Phase, res Result) string {
	if res.Reason == "" {
		return ReasonPhaseFailed
	}
	return reasonOf(phase, res)
}

// errorMessage prefers the phase's own sentence, because it names the URL or the
// object that answered badly.
func errorMessage(phase Phase, res Result, err error) string {
	if res.Message != "" {
		return res.Message
	}
	return fmt.Sprintf("%s: %v", phase.Name(), err)
}

// mergeObjects folds this pass's observations into status.objects.
//
// When complete is true the list is pruned to what was reported, so an object
// deleted from vSphere does not linger in status forever. On a partial pass the
// previous entries are kept, because the phases that did not run still own them.
func mergeObjects(previous, observed []v1alpha1.ObservedObject, complete bool) []v1alpha1.ObservedObject {
	merged := map[string]v1alpha1.ObservedObject{}
	if !complete {
		for _, o := range previous {
			merged[o.Kind+"/"+o.Name] = o
		}
	}
	for _, o := range observed {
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

// minimumRequeue returns the smallest non-zero requeue the phases asked for, or
// fallback when they asked for none.
func minimumRequeue(results []Result, fallback time.Duration) time.Duration {
	var min time.Duration
	for _, r := range results {
		if r.RequeueAfter > 0 && (min == 0 || r.RequeueAfter < min) {
			min = r.RequeueAfter
		}
	}
	if min == 0 {
		return fallback
	}
	return min
}

func (r *Reconciler) now() time.Time {
	if r.Clock != nil {
		return r.Clock()
	}
	return time.Now()
}

// deadline returns the whole-environment deadline: creation time plus the
// spec's timeout, defaulted.
func deadline(env *v1alpha1.NestedEnvironment) time.Time {
	seconds := int32(defaultTimeoutSeconds)
	if env.Spec.TimeoutSeconds != nil && *env.Spec.TimeoutSeconds > 0 {
		seconds = *env.Spec.TimeoutSeconds
	}
	return env.CreationTimestamp.Add(time.Duration(seconds) * time.Second)
}

func phaseNames(phases []Phase) string {
	names := make([]string, 0, len(phases))
	for _, p := range phases {
		names = append(names, p.Name())
	}
	return fmt.Sprint(names)
}
