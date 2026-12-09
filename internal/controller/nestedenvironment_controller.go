package controller

import (
	"context"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/jcpowermac/nested-provisioner/api/v1alpha1"
	"github.com/jcpowermac/nested-provisioner/internal/platform"
)

// blockRequeue is how long a failed or blocked environment waits before it is
// retried. Long enough not to hot-loop, short enough that CI notices.
const blockRequeue = 2 * time.Minute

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

	// Derive first: both the create and the delete path need the names, and an
	// unparseable spec must not stop teardown from finding objects by label.
	top, deriveErr := platform.Derive(&env)

	// Deletion path: the finalizer is the only teardown driver (design §5.1).
	if !env.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, &env, top)
	}

	if !controllerutil.ContainsFinalizer(&env, FinalizerName) {
		controllerutil.AddFinalizer(&env, FinalizerName)
		if err := r.Update(ctx, &env); err != nil {
			return ctrl.Result{}, fmt.Errorf("add finalizer: %w", err)
		}
		// Re-read so the status subresource update below has a fresh object.
		if err := r.Get(ctx, req.NamespacedName, &env); err != nil {
			return ctrl.Result{}, err
		}
	}

	if deriveErr != nil {
		setCondition(&env, metav1.Condition{
			Type: v1alpha1.ConditionDegraded, Status: metav1.ConditionTrue,
			Reason: ReasonInvalidSpec, Message: deriveErr.Error(),
		})
		setCondition(&env, metav1.Condition{
			Type: v1alpha1.ConditionReady, Status: metav1.ConditionFalse,
			Reason: ReasonInvalidSpec, Message: deriveErr.Error(),
		})
		env.Status.ObservedGeneration = env.Generation
		env.Status.LastSyncTime = &metav1.Time{Time: r.now()}
		return ctrl.Result{RequeueAfter: blockRequeue}, r.updateStatus(ctx, &env)
	}

	env.Status.Topology = v1alpha1.ObservedTopology{
		Datacenters: int32(len(top.Datacenters)),
		Clusters:    int32(len(top.Clusters)),
		Hosts:       int32(len(top.Hosts)),
	}

	results := make([]Result, 0, len(r.Phases))
	var observed []v1alpha1.ObservedObject
	for _, phase := range r.Phases {
		res, err := phase.Reconcile(ctx, &env, top)
		if err != nil {
			log.Error(err, "phase failed", "phase", phase.Name())
			setCondition(&env, metav1.Condition{
				Type: v1alpha1.ConditionDegraded, Status: metav1.ConditionTrue,
				Reason: ReasonPhaseFailed, Message: fmt.Sprintf("%s: %v", phase.Name(), err),
			})
			setCondition(&env, metav1.Condition{
				Type: v1alpha1.ConditionProgressing, Status: metav1.ConditionFalse,
				Reason: ReasonPhaseFailed, Message: phase.Name(),
			})
			setCondition(&env, metav1.Condition{
				Type: v1alpha1.ConditionReady, Status: metav1.ConditionFalse,
				Reason: ReasonPhaseFailed, Message: phase.Name(),
			})
			env.Status.ObservedGeneration = env.Generation
			return ctrl.Result{RequeueAfter: blockRequeue}, r.updateStatus(ctx, &env)
		}
		results = append(results, res)
		observed = append(observed, res.Objects...)
		if !res.Done {
			// Stop at the first phase that still has work: later phases depend
			// on earlier ones (design §13.4 ordering).
			setCondition(&env, metav1.Condition{
				Type: v1alpha1.ConditionProgressing, Status: metav1.ConditionTrue,
				Reason: phase.Name(), Message: fmt.Sprintf("%s is converging", phase.Name()),
			})
			setCondition(&env, metav1.Condition{
				Type: v1alpha1.ConditionReady, Status: metav1.ConditionFalse,
				Reason: phase.Name(), Message: fmt.Sprintf("%s is converging", phase.Name()),
			})
			meta.RemoveStatusCondition(&env.Status.Conditions, v1alpha1.ConditionDegraded)
			env.Status.Objects = objectIndex(&env, observed)
			env.Status.ObservedGeneration = env.Generation
			env.Status.LastSyncTime = &metav1.Time{Time: r.now()}
			return ctrl.Result{RequeueAfter: requeueOr(res.RequeueAfter)}, r.updateStatus(ctx, &env)
		}
	}

	setCondition(&env, metav1.Condition{
		Type: v1alpha1.ConditionReady, Status: metav1.ConditionTrue,
		Reason: v1alpha1.ReasonProvisioned, Message: "environment is ready",
	})
	setCondition(&env, metav1.Condition{
		Type: v1alpha1.ConditionProgressing, Status: metav1.ConditionFalse,
		Reason: v1alpha1.ReasonProvisioned, Message: "all phases converged",
	})
	meta.RemoveStatusCondition(&env.Status.Conditions, v1alpha1.ConditionDegraded)
	env.Status.Objects = objectIndex(&env, observed)
	env.Status.ObservedGeneration = env.Generation
	env.Status.LastSyncTime = &metav1.Time{Time: r.now()}

	return ctrl.Result{RequeueAfter: minimumRequeue(results)}, r.updateStatus(ctx, &env)
}

// finalize runs teardown in reverse phase order and releases the finalizer only
// when every phase is done. A phase that cannot reach vSphere keeps the
// finalizer and records DeletingBlocked (design §14.5).
func (r *Reconciler) finalize(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	if !controllerutil.ContainsFinalizer(env, FinalizerName) {
		return ctrl.Result{}, nil
	}
	if top == nil {
		// An invalid spec must not make the object undeletable: teardown works
		// from the environment name and the owner label alone.
		top = &platform.Topology{Environment: env.Name, VCenterVM: env.Name + platform.VCenterVMSuffix}
	}

	var blocked error
	for i := len(r.Phases) - 1; i >= 0; i-- {
		phase := r.Phases[i]
		if err := phase.Delete(ctx, env, top); err != nil {
			log.Error(err, "teardown blocked", "phase", phase.Name())
			blocked = fmt.Errorf("%s: %w", phase.Name(), err)
			break
		}
	}

	if blocked != nil {
		setCondition(env, metav1.Condition{
			Type: v1alpha1.ConditionDegraded, Status: metav1.ConditionTrue,
			Reason: ReasonDeletingBlocked, Message: blocked.Error(),
		})
		env.Status.ObservedGeneration = env.Generation
		return ctrl.Result{RequeueAfter: blockRequeue}, r.updateStatus(ctx, env)
	}

	controllerutil.RemoveFinalizer(env, FinalizerName)
	if err := r.Update(ctx, env); err != nil {
		return ctrl.Result{}, fmt.Errorf("remove finalizer: %w", err)
	}
	return ctrl.Result{}, nil
}

func (r *Reconciler) updateStatus(ctx context.Context, env *v1alpha1.NestedEnvironment) error {
	return r.Status().Update(ctx, env)
}

func requeueOr(d time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return blockRequeue
}

// SetupWithManager registers the controller. Non-Ready environments are listed
// at startup so a restart resumes them instead of waiting for a resync
// (design §14.3).
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.NestedEnvironment{}).
		Named("nestedenvironment").
		Complete(r)
}
