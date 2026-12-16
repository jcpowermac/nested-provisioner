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
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/jcpowermac/nested-provisioner/api/v1alpha1"
	"github.com/jcpowermac/nested-provisioner/internal/platform"
)

// fabricPhaseName and vcenterPhaseName are the two phases that bracket the nested
// appliance in teardown: fabric deletes inside the nested vCenter, vcenter destroys
// the appliance VM. Named here rather than imported because those packages import
// this one.
const (
	fabricPhaseName  = "fabric"
	vcenterPhaseName = "vcenter"
)

// statusPatchTimeout bounds the status write, which runs on a context of its own so
// an expired convergence deadline cannot stop the failure being published.
const statusPatchTimeout = 15 * time.Second

// Reconciler converges NestedEnvironments by running its phases in order.
type Reconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// Phases run in this order and are deleted in reverse.
	Phases []Phase
	// Clock is injectable for tests.
	Clock func() time.Time
}

// Reconcile drives one environment towards Ready, or its objects towards gone.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	var env v1alpha1.NestedEnvironment
	if err := r.Get(ctx, req.NamespacedName, &env); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	// Captured before any mutation: MergeFrom diffs against this, so the patch
	// carries only what this reconcile actually changed.
	statusBase := env.DeepCopy()

	top, deriveErr := platform.Derive(&env)

	// Deletion path: the finalizer is the only teardown driver (design §5.1).
	if !env.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, &env, top)
	}

	if !controllerutil.ContainsFinalizer(&env, FinalizerName) {
		base := env.DeepCopy()
		controllerutil.AddFinalizer(&env, FinalizerName)
		if err := r.Patch(ctx, &env, client.MergeFrom(base)); err != nil {
			// A conflict here means another writer touched the object; requeue
			// rather than fail, and never loop hot on it.
			if apierrors.IsConflict(err) {
				return ctrl.Result{RequeueAfter: blockRequeue}, nil
			}
			return ctrl.Result{}, fmt.Errorf("add finalizer: %w", err)
		}
	}

	if deriveErr != nil {
		return r.degrade(ctx, &env, statusBase, ReasonInvalidSpec, deriveErr.Error(), false)
	}

	// Enforced before any phase runs: a changed target would otherwise be
	// converged into a second inventory, alongside — not instead of — the VMs
	// already built in the first. The API server refuses such an update too (the
	// CEL rule on spec.deploymentTarget); this catches a CR recreated from a
	// stale manifest and a CRD applied before that rule existed.
	if err := lockDeploymentTarget(&env); err != nil {
		return r.degrade(ctx, &env, statusBase, ReasonInvalidSpec, err.Error(), false)
	}

	// The whole-environment budget, enforced here rather than by the step: a
	// phase that never finishes must become a visible failure (design §14.4).
	// It applies while converging only: a Ready environment must not turn into a
	// Timeout failure merely because time passed.
	// Sticky: once this environment has been provisioned we never apply the
	// convergence budget again, even if a later pass reports not-ready (a
	// transient vCenter blip would otherwise flip Ready false and re-arm the
	// timeout, which then fires on a healthy environment).
	// Ready also counts, so an environment provisioned before this condition
	// existed does not get its budget re-armed.
	provisioned := meta.IsStatusConditionTrue(env.Status.Conditions, ConditionProvisioned) ||
		meta.IsStatusConditionTrue(env.Status.Conditions, v1alpha1.ConditionReady)
	if !provisioned {
		if now := r.now(); now.After(deadline(&env)) {
			return r.degrade(ctx, &env, statusBase, v1alpha1.ReasonTimeout,
				fmt.Sprintf("environment exceeded spec.timeoutSeconds; deadline was %s",
					deadline(&env).UTC().Format(time.RFC3339)), false)
		}
		// The budget bounds the pass, not just its start: an appliance download can
		// run for as long as the fetch allows, and a pass that outlives the deadline
		// would keep holding a vCenter session after the environment has already failed.
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline(&env))
		defer cancel()
	}

	env.Status.Topology = v1alpha1.ObservedTopology{
		Datacenters: int32(len(top.Datacenters)),
		Clusters:    int32(len(top.Clusters)),
		Hosts:       int32(len(top.Hosts)),
	}
	// spec.lease is provenance only: recorded where a human looks for it, and
	// read by nothing. The operator places from spec.deploymentTarget alone
	// (design §13.3).
	if env.Spec.Lease.Name != "" {
		env.Status.LeaseRef = &v1alpha1.LeaseReference{
			Name:      env.Spec.Lease.Name,
			Namespace: env.Spec.Lease.Namespace,
		}
	}

	results := make([]Result, 0, len(r.Phases))
	var observed []v1alpha1.ObservedObject
	for _, phase := range r.Phases {
		res, err := phase.Reconcile(ctx, &env, top)
		if err != nil {
			// INFO, not Error: every failure that reaches here is vSphere or the
			// network saying no — a 404 OVA, an unreachable vCenter — and status
			// already names it. zap attaches the stack trace at ERROR, and that
			// trace is what used to bury this message in `oc logs`. ERROR is left
			// for errors this controller returns, which are its own bugs.
			log.Info("phase failed", "phase", phase.Name(), "reason", errorReason(phase, res), "error", err.Error())
			// Published in status and never returned: a returned error is a
			// controller-runtime stack trace and a "returned both a non-zero result
			// and an error" warning, for a condition the environment already names.
			// Keep everything this pass observed, not only the phase that failed: a
			// failed phase that already created hosts must still report them (status
			// stops explaining what exists, and teardown loses its fallback list),
			// and a stale object from an earlier pass is how a host keeps an address
			// it no longer has and blocks the phases behind it.
			env.Status.Objects = mergeObjects(env.Status.Objects, append(observed, res.Objects...), false)
			setObjectDeadlines(env.Status.Objects, r.now().Add(blockRequeue))
			if res.VCenter != nil {
				env.Status.VCenter = res.VCenter
			}
			return r.degrade(ctx, &env, statusBase, errorReason(phase, res),
				errorMessage(phase, res, err), true)
		}
		results = append(results, res)
		observed = append(observed, res.Objects...)
		if res.VCenter != nil {
			env.Status.VCenter = res.VCenter
		}
		if !res.Done {
			// Stop at the first phase that still has work: later phases depend
			// on earlier ones (design §13.4 ordering).
			reason := reasonOf(phase, res)
			msg := res.Message
			if msg == "" {
				msg = fmt.Sprintf("%s is converging", phase.Name())
			}
			setCondition(&env, metav1.Condition{Type: v1alpha1.ConditionProgressing, Status: metav1.ConditionTrue, Reason: reason, Message: msg})
			setCondition(&env, metav1.Condition{Type: v1alpha1.ConditionReady, Status: metav1.ConditionFalse, Reason: reason, Message: msg})
			meta.RemoveStatusCondition(&env.Status.Conditions, v1alpha1.ConditionDegraded)
			env.Status.Objects = mergeObjects(env.Status.Objects, observed, false)
			after := minimumRequeue(results, blockRequeue)
			setObjectDeadlines(env.Status.Objects, r.now().Add(after))
			env.Status.ObservedGeneration = env.Generation
			env.Status.LastSyncTime = &metav1.Time{Time: r.now()}
			return r.requeueAfter(ctx, after, &env, statusBase)
		}
	}

	setCondition(&env, metav1.Condition{Type: v1alpha1.ConditionReady, Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonProvisioned, Message: "environment is ready"})
	setCondition(&env, metav1.Condition{Type: ConditionProvisioned, Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonProvisioned, Message: "provisioned at least once"})
	setCondition(&env, metav1.Condition{Type: v1alpha1.ConditionProgressing, Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonProvisioned, Message: "all phases converged"})
	meta.RemoveStatusCondition(&env.Status.Conditions, v1alpha1.ConditionDegraded)
	env.Status.Objects = mergeObjects(env.Status.Objects, observed, true)
	setObjectDeadlines(env.Status.Objects, time.Time{})
	env.Status.ObservedGeneration = env.Generation
	env.Status.LastSyncTime = &metav1.Time{Time: r.now()}

	// A Ready environment is still re-checked: without this, drift, a deleted
	// VM is never noticed.
	return r.requeueAfter(ctx, minimumRequeue(results, pollInterval), &env, statusBase)
}

// degrade records a failure and asks for a retry. touchSync says whether this
// path actually talked to vSphere, because LastSyncTime means exactly that and
// CI's staleness check depends on it (design §14.9).
//
// An expected failure — vSphere said no, the OVA is a 404, a host is still
// booting — is published in status and not returned: an error here makes
// controller-runtime log "Reconciler error" with a Go stack trace, which is the
// noise this operator's logging rework exists to remove. Only a failure of the
// status patch itself is returned, and alone, never beside a Result.
func (r *Reconciler) degrade(ctx context.Context, env *v1alpha1.NestedEnvironment, base *v1alpha1.NestedEnvironment, reason, message string, touchSync bool) (ctrl.Result, error) {
	setCondition(env, metav1.Condition{Type: v1alpha1.ConditionDegraded, Status: metav1.ConditionTrue, Reason: reason, Message: message})
	setCondition(env, metav1.Condition{Type: v1alpha1.ConditionProgressing, Status: metav1.ConditionFalse, Reason: reason, Message: message})
	setCondition(env, metav1.Condition{Type: v1alpha1.ConditionReady, Status: metav1.ConditionFalse, Reason: reason, Message: message})
	env.Status.ObservedGeneration = env.Generation
	if touchSync {
		env.Status.LastSyncTime = &metav1.Time{Time: r.now()}
	}
	return r.requeueAfter(ctx, blockRequeue, env, base)
}

// finalize runs teardown in reverse phase order and releases the finalizer only
// when every phase is done.
func (r *Reconciler) finalize(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	if !controllerutil.ContainsFinalizer(env, FinalizerName) {
		return ctrl.Result{}, nil
	}

	// Topology is nil when the spec is invalid. Teardown then works from the
	// name and the owner label, which is the whole contract of DeleteScope.
	statusBase := env.DeepCopy()
	scope := &DeleteScope{Environment: env.Name, OwnerLabel: OwnerLabel, Topology: top}

	var failures, skipped []string
	failed := map[string]bool{}
	succeeded := map[string]bool{}
	for i := len(r.Phases) - 1; i >= 0; i-- {
		phase := r.Phases[i]
		err := phase.Delete(ctx, env, scope)
		var skip *Skipped
		if errors.As(err, &skip) {
			// Not a failure: a phase that cannot locate its objects must not stop
			// the VM reclaim, which is what actually returns the capacity. It is a
			// remainder all the same, recorded in status below.
			log.Info("teardown step skipped", "phase", phase.Name(), "reason", skip.Reason)
			skipped = append(skipped, fmt.Sprintf("%s skipped: %s", phase.Name(), skip.Reason))
			continue
		}
		if err != nil {
			// INFO for the same reason: vSphere refusing a delete is a condition the
			// status names, not a bug.
			log.Info("teardown blocked", "phase", phase.Name(), "error", err.Error())
			failures = append(failures, fmt.Sprintf("%s: %v", phase.Name(), err))
			failed[phase.Name()] = true
			continue
		}
		succeeded[phase.Name()] = true
	}

	// A fabric-only failure is moot once the appliance that serves it and every host
	// VM are confirmed destroyed through the hosting vCenter: fabric deletes inside
	// the nested vCenter, whose VM is gone, so retrying it can only fail against a
	// dead address and would wedge teardown for the whole grace period. Both
	// successes are required — a fake or partial phase set keeps the old behaviour.
	if len(failed) == 1 && failed[fabricPhaseName] && succeeded[vcenterPhaseName] && succeeded[vmPhaseName] {
		log.Info("teardown ignoring a fabric failure: the nested vCenter and its hosts were destroyed through the hosting vCenter",
			"environment", env.Name, "error", failures[0])
		failures = nil
	}

	// The phases are ordered fabric, then vcenter, then vms, so the nested
	// objects go before the appliance that serves them; every phase runs anyway,
	// because deleting the VMs through the hosting vCenter is what actually
	// reclaims the capacity (design §8). One refused fabric step must not leave the
	// appliance powered on and the lease held for nothing.
	parts := append(append([]string{}, skipped...), failures...)
	if succeeded[vmPhaseName] && len(parts) > 0 {
		parts = append(parts, "the VMs were reclaimed through the hosting vCenter")
	}
	remainder := strings.Join(parts, "; ")

	if remainder != "" {
		// Name what teardown left behind, so a human can act on it: the object goes
		// away after the grace period whether or not anything could reach it.
		message := remainder + "; the remainder is the label sweep's or a human's to reclaim"
		// Stamp the moment the finalizer may be released, so it is released after a
		// bounded grace period instead of wedging the namespace forever. The deadline
		// — not the block's start — is what the annotation holds: storing the start
		// made the second pass compute a start of now-30m and expire at once.
		deadline := r.now().Add(teardownGrace)
		parsedOK := false
		if v, ok := env.Annotations[TeardownDeadlineAnnotation]; ok {
			if parsed, err := time.Parse(time.RFC3339, v); err == nil {
				deadline = parsed
				parsedOK = true
			}
		}
		if !parsedOK {
			base := env.DeepCopy()
			if env.Annotations == nil {
				env.Annotations = map[string]string{}
			}
			env.Annotations[TeardownDeadlineAnnotation] = deadline.Format(time.RFC3339)
			if err := r.Patch(ctx, env, client.MergeFrom(base)); err != nil {
				return ctrl.Result{RequeueAfter: blockRequeue}, nil
			}
		}

		if !r.now().Before(deadline) {
			log.Info("releasing finalizer after teardown grace period; the remainder is the label sweep's or a human's",
				"environment", env.Name, "remainder", remainder)
		} else {
			setCondition(env, metav1.Condition{Type: v1alpha1.ConditionDegraded, Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonDeletingBlocked, Message: message})
			setCondition(env, metav1.Condition{Type: v1alpha1.ConditionProgressing, Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonDeletingBlocked, Message: message})
			setCondition(env, metav1.Condition{Type: v1alpha1.ConditionReady, Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonDeletingBlocked, Message: message})
			env.Status.ObservedGeneration = env.Generation
			return r.requeueAfter(ctx, blockRequeue, env, statusBase)
		}
	}

	base := env.DeepCopy()
	controllerutil.RemoveFinalizer(env, FinalizerName)
	delete(env.Annotations, TeardownDeadlineAnnotation)
	if err := r.Patch(ctx, env, client.MergeFrom(base)); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{RequeueAfter: blockRequeue}, nil
		}
		return ctrl.Result{}, fmt.Errorf("remove finalizer: %w", err)
	}
	return ctrl.Result{}, nil
}

// updateStatus patches only the status fields this reconcile changed. A patch
// (not an Update) means a concurrent writer of spec or metadata cannot conflict
// with it, and there is no retry loop sleeping inside a reconcile.
func (r *Reconciler) updateStatus(ctx context.Context, env, base *v1alpha1.NestedEnvironment) error {
	if equality.Semantic.DeepEqual(base.Status, env.Status) {
		return nil
	}
	// The pass may have failed because its own convergence deadline expired, which
	// leaves ctx already canceled; WithoutCancel keeps its values (log fields) and a
	// fresh short timeout gives the patch room to land.
	statusCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), statusPatchTimeout)
	defer cancel()
	if err := r.Status().Patch(statusCtx, env, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("patch status: %w", err)
	}
	return nil
}

// lockDeploymentTarget records the target this environment was built against and
// refuses a later disagreement. A nil status means nothing has been built here
// yet, so the current spec is the truth and is recorded for the next pass.
func lockDeploymentTarget(env *v1alpha1.NestedEnvironment) error {
	if env.Status.DeploymentTarget == nil {
		env.Status.DeploymentTarget = env.Spec.DeploymentTarget.DeepCopy()
		return nil
	}
	if equality.Semantic.DeepEqual(env.Spec.DeploymentTarget, *env.Status.DeploymentTarget) {
		return nil
	}
	was := env.Status.DeploymentTarget
	now := env.Spec.DeploymentTarget
	return fmt.Errorf("spec.deploymentTarget is immutable once built: this environment was built in %s/%s/%s, the spec now asks for %s/%s/%s; delete and recreate the environment to build somewhere else",
		was.Server, was.Datacenter, was.ComputeCluster, now.Server, now.Datacenter, now.ComputeCluster)
}

// requeueAfter publishes the status and asks for the retry, in one step. A failed
// patch is an API error this controller cannot classify, so it is returned with an
// empty Result: controller-runtime then backs off and logs it once, where a Result
// beside an error only earns a warning that both were returned.
func (r *Reconciler) requeueAfter(ctx context.Context, after time.Duration, env, base *v1alpha1.NestedEnvironment) (ctrl.Result, error) {
	if err := r.updateStatus(ctx, env, base); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: after}, nil
}

// setObjectDeadlines records when the next pass looks at each object. The
// in-memory requeue dies with the pod; this is what survives a restart and
// lets the startup re-list (and a human) see that a wait was interrupted
// (design §14.3). A zero at clears: a converged environment waits on nothing.
func setObjectDeadlines(objects []v1alpha1.ObservedObject, at time.Time) {
	for i := range objects {
		if at.IsZero() {
			objects[i].Deadline = nil
			continue
		}
		objects[i].Deadline = &metav1.Time{Time: at}
	}
}

// startupRelist enqueues every environment in the namespace. A restart loses
// every in-memory RequeueAfter (design §14.3): without this, a controller that
// comes back mid-wait leaves its Progressing environments sitting untouched
// until the resync, a deleting one is never finalized (its deletion event was
// consumed by the previous pod), and a Ready one never re-arms its 5-minute
// drift poll (§14.9). The source starts after the controller's cache has
// synced, so this List sees the world; a reconcile is idempotent and cheap,
// which is what makes re-arming all three states safe.
func (r *Reconciler) startupRelist(ctx context.Context, q workqueue.TypedRateLimitingInterface[ctrl.Request]) error {
	var envs v1alpha1.NestedEnvironmentList
	if err := r.List(ctx, &envs); err != nil {
		return fmt.Errorf("re-list environments: %w", err)
	}
	for i := range envs.Items {
		env := &envs.Items[i]
		logf.FromContext(ctx).Info("requeueing an environment after restart", "environment", env.Name)
		q.Add(ctrl.Request{NamespacedName: types.NamespacedName{Namespace: env.Namespace, Name: env.Name}})
	}
	return nil
}

// deletionStarted reports the Update that flips metadata.deletionTimestamp:
// it is not a generation change, so GenerationChangedPredicate drops it, and
// without it teardown waits for the next requeue instead of starting at once.
func deletionStarted(e event.UpdateEvent) bool {
	return e.ObjectNew.GetDeletionTimestamp() != nil && e.ObjectOld.GetDeletionTimestamp() == nil
}

// SetupWithManager registers the controller. maxConcurrent must cover peak
// concurrent environments: a reconcile never blocks on a 20-40 minute OVF
// deploy, but it still occupies a worker while it runs (design §14.1).
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager, maxConcurrent int) error {
	if maxConcurrent < 1 {
		maxConcurrent = 1
	}
	return ctrl.NewControllerManagedBy(mgr).
		// Spec changes, and the flip that starts deletion. GenerationChanged
		// alone drops the deletionTimestamp update — it is not a generation
		// change — so teardown would wait for the next requeue (up to 5 minutes
		// on a Ready environment, or forever after a restart, which is what the
		// startup re-list exists to repair). Every pass stamps status.lastSyncTime,
		// and a status write is an update on the watched object: without the
		// generation gate the controller wakes itself, and a Ready environment
		// re-converged every ~10s instead of the 5 minute pollInterval — a full
		// vSphere sweep six times a minute. Drift is still corrected, by that
		// requeue, which is what §5.4 promises.
		For(&v1alpha1.NestedEnvironment{}, builder.WithPredicates(
			predicate.Or(
				predicate.GenerationChangedPredicate{},
				predicate.Funcs{UpdateFunc: deletionStarted},
			),
		)).
		// The startup re-list (design §14.3): it runs once when the source starts,
		// after the cache has synced, so the List it does sees the world.
		WatchesRawSource(source.Func(r.startupRelist)).
		Named("nestedenvironment").
		WithOptions(controller.Options{MaxConcurrentReconciles: maxConcurrent}).
		Complete(r)
}
