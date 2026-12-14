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

// Package fabric converges the nested vCenter's own configuration: datacenters,
// clusters, hosts, datastores, the distributed switch, portgroups, tags and DRS
// host groups.
package fabric

import (
	"context"
	"errors"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/jcpowermac/nested-provisioner/api/v1alpha1"
	"github.com/jcpowermac/nested-provisioner/internal/controller"
	"github.com/jcpowermac/nested-provisioner/internal/platform"
	"github.com/jcpowermac/nested-provisioner/internal/vsphere/ensure"
)

// Fabric is the vSphere surface this phase needs, one call per ordered step. It
// is an interface so the ordering, the short-circuit and the reported objects are
// testable without a nested vCenter.
type Fabric interface {
	// EnsureDatacenters creates the nested datacenters.
	EnsureDatacenters(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) ([]v1alpha1.ObservedObject, error)
	// EnsureClusters creates the clusters and their resource pools.
	EnsureClusters(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) ([]v1alpha1.ObservedObject, error)
	// EnsureHosts adds the nested ESXi hosts to their clusters.
	EnsureHosts(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) ([]v1alpha1.ObservedObject, error)
	// EnsureHostConfig converges the per-host settings the datastore step needs.
	EnsureHostConfig(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) ([]v1alpha1.ObservedObject, error)
	// EnsureDatastores creates the per-host VMFS datastores.
	EnsureDatastores(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) ([]v1alpha1.ObservedObject, error)
	// EnsureSharedDatastore mounts the shared datastore on every host; nil
	// plans mean it is a no-op.
	EnsureSharedDatastore(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) ([]v1alpha1.ObservedObject, error)
	// EnsureDvs creates the distributed switch.
	EnsureDvs(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) ([]v1alpha1.ObservedObject, error)
	// EnsureDvsHosts joins the hosts to the distributed switch.
	EnsureDvsHosts(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) ([]v1alpha1.ObservedObject, error)
	// EnsurePortGroups creates the portgroups the installer's failure domains use.
	EnsurePortGroups(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) ([]v1alpha1.ObservedObject, error)
	// EnsureTags creates and attaches the zone and region tags.
	EnsureTags(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) ([]v1alpha1.ObservedObject, error)
	// EnsureHostGroups creates the DRS host groups the zone affinity depends on.
	EnsureHostGroups(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) ([]v1alpha1.ObservedObject, error)
	// DeleteStep removes the objects of one named step. It must be idempotent and
	// must tolerate the objects already being gone.
	DeleteStep(ctx context.Context, env *v1alpha1.NestedEnvironment, scope *controller.DeleteScope, step string) error
}

// Phase runs the fabric steps in dependency order.
type Phase struct {
	fabric Fabric
}

// New returns the fabric phase.
func New(f Fabric) *Phase { return &Phase{fabric: f} }

// Name is the condition reason CI sees.
func (p *Phase) Name() string { return "fabric" }

// step is one ordered call.
type step struct {
	label string
	fn    func(context.Context, *v1alpha1.NestedEnvironment, *platform.Topology) ([]v1alpha1.ObservedObject, error)
}

// steps is the dependency order, and it is not negotiable: a host needs its
// cluster, a datastore needs its host, a portgroup needs its switch, tags need
// the objects they tag, and host groups need the hosts.
//
// "host config" sits between the hosts and the datastores because it rescans
// each host's HBAs: a freshly added host can be missing its disk inventory, and
// the datastore step has nothing to format until that scan has run.
//
// "dvs host" sits between the switch and its portgroups because a portgroup is
// only reachable from a host that is a member of the switch it is on.
func (p *Phase) steps() []step {
	return []step{
		{"datacenters", p.fabric.EnsureDatacenters},
		{"clusters", p.fabric.EnsureClusters},
		{"hosts", p.fabric.EnsureHosts},
		{"host config", p.fabric.EnsureHostConfig},
		{"datastores", p.fabric.EnsureDatastores},
		{"shared datastore", p.fabric.EnsureSharedDatastore},
		{"dvswitch", p.fabric.EnsureDvs},
		{"dvs host", p.fabric.EnsureDvsHosts},
		{"portgroups", p.fabric.EnsurePortGroups},
		{"tags", p.fabric.EnsureTags},
		{"host groups", p.fabric.EnsureHostGroups},
	}
}

// retryInterval is how long a step in progress waits before being tried again.
const retryInterval = 30 * time.Second

// Reconcile converges every fabric step once. The steps are synchronous vSphere
// operations, so the phase completes in one pass; anything that needs to wait
// (a host connecting) is a condition on the object, not a requeue here.
func (p *Phase) Reconcile(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) (controller.Result, error) {
	if p.fabric == nil {
		return controller.Result{}, fmt.Errorf("fabric: no fabric implementation configured")
	}

	var objects []v1alpha1.ObservedObject
	for _, s := range p.steps() {
		done := controller.Step(ctx, p.Name(), s.label, "")
		observed, err := s.fn(ctx, env, top)
		done(err)
		objects = append(objects, observed...)
		if err != nil {
			// A host that exists but is not usable yet — still connecting, or no
			// DHCP lease — is a wait, not a failure. Degrading on it is what makes a
			// nested ESXi that is simply still booting look like a broken
			// environment (the sentinel exists for exactly this).
			if errors.Is(err, ensure.ErrNotReady) {
				return controller.Result{Objects: objects, RequeueAfter: retryInterval}, nil
			}
			// Report what exists before failing: a partially configured nested
			// vCenter must still explain itself (design §5.7).
			return controller.Result{Objects: objects}, fmt.Errorf("fabric: %s: %w", s.label, err)
		}
	}

	// The host groups are the last step, so a complete pass means the nested
	// vCenter matches what the installer's failure domains expect.
	env.Status.Topology = v1alpha1.ObservedTopology{
		Datacenters: int32(len(top.Datacenters)),
		Clusters:    int32(len(top.UniqueClusters())),
		Hosts:       int32(len(top.Hosts)),
	}
	return controller.Result{Objects: objects, Done: true}, nil
}

// Delete removes the fabric objects in the reverse of the order they were
// created. The order is enforced here rather than delegated: deleting a
// datacenter before its clusters wedges teardown on ResourceInUse, and the
// finalizer would then hold until the grace period expires.
func (p *Phase) Delete(ctx context.Context, env *v1alpha1.NestedEnvironment, scope *controller.DeleteScope) error {
	if p.fabric == nil {
		return nil
	}
	if controller.Targetless(env) {
		// The nested objects cannot be located without a placement, and they do
		// not need to be: they live in the nested vCenter, whose appliance VM the
		// vms phase reclaims, and the fabric goes with it (design §8).
		return &controller.Skipped{Reason: "spec.deploymentTarget is empty, so the fabric objects cannot be located; they live in the nested vCenter and go with its VM"}
	}
	steps := p.steps()
	for i := len(steps) - 1; i >= 0; i-- {
		done := controller.Step(ctx, p.Name(), "delete "+steps[i].label, "")
		err := p.fabric.DeleteStep(ctx, env, scope, steps[i].label)
		done(err)
		if err != nil {
			return fmt.Errorf("fabric: delete %s: %w", steps[i].label, err)
		}
	}
	return nil
}

// Object is a convenience for implementations building their result lists.
func Object(kind, name string) v1alpha1.ObservedObject {
	return v1alpha1.ObservedObject{
		Kind: kind,
		Name: name,
		Conditions: []metav1.Condition{{
			Type:               "Configured",
			Status:             metav1.ConditionTrue,
			Reason:             "Converged",
			Message:            kind + " is configured",
			LastTransitionTime: metav1.Now(),
		}},
	}
}

var _ controller.Phase = (*Phase)(nil)
