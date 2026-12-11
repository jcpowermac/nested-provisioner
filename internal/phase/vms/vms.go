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

// Package vms converges the virtual machines of a nested environment: the ESXi
// hosts in parallel, then the vCenter appliance they host.
package vms

import (
	"context"
	"fmt"
	"time"

	"golang.org/x/sync/errgroup"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/jcpowermac/nested-provisioner/api/v1alpha1"
	"github.com/jcpowermac/nested-provisioner/internal/controller"
	"github.com/jcpowermac/nested-provisioner/internal/platform"
)

const (
	// retryInterval is how soon a VM that is still booting is looked at again.
	retryInterval = 30 * time.Second
	// defaultConcurrency is the per-phase host limit when nothing is configured.
	defaultConcurrency = 4
)

// Host is the observed state of one nested ESXi host.
type Host struct {
	Name            string
	ManagedObjectID string
	Address         string
	// AddressNote is why the host has no address yet, so status can say so
	// instead of waiting silently.
	AddressNote string
	PoweredOn   bool
}

// Provisioner is the vSphere surface this phase needs. Keeping it an interface
// is what makes the ordering, the parallelism and the status shape testable
// without a vCenter.
type Provisioner interface {
	// EnsureFolder creates <datacenter>/vm/nested if it is missing.
	EnsureFolder(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) error
	// EnsureHost converges one ESXi host by name.
	EnsureHost(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology, host string) (Host, error)
	// DeleteHost removes one ESXi host by name.
	DeleteHost(ctx context.Context, env *v1alpha1.NestedEnvironment, scope *controller.DeleteScope, host string) error
	// Reclaim destroys this environment's VMs when spec.deploymentTarget is empty,
	// finding them by name and owner annotation through the hosting vCenters the
	// credential Secret names.
	Reclaim(ctx context.Context, env *v1alpha1.NestedEnvironment) error
	// PruneHosts destroys the hosts this environment owns that spec.hosts no
	// longer names, and returns their names.
	PruneHosts(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) ([]string, error)
}

// Phase provisions the VMs.
type Phase struct {
	provisioner Provisioner
	concurrency int
}

// New returns the vms phase. concurrency <= 0 means the default.
func New(p Provisioner, concurrency int) *Phase {
	if concurrency <= 0 {
		concurrency = defaultConcurrency
	}
	return &Phase{provisioner: p, concurrency: concurrency}
}

// Name is the condition reason CI sees.
func (p *Phase) Name() string { return "vms" }

// Reconcile converges the folder, then the hosts in parallel, then the vCenter.
//
// Hosts are reported as objects even when they are not ready yet: that list is
// how a stuck host is identified without reading the controller's log.
func (p *Phase) Reconcile(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) (controller.Result, error) {
	if p.provisioner == nil {
		return controller.Result{}, fmt.Errorf("vms: no provisioner configured")
	}
	done := controller.Step(ctx, p.Name(), "folder", "")
	err := p.provisioner.EnsureFolder(ctx, env, top)
	done(err)
	if err != nil {
		return controller.Result{}, fmt.Errorf("vms: folder: %w", err)
	}

	// Hosts run in parallel; the Ansible's serial: 1 is the wall clock this
	// rewrite exists to fix (design §4).
	results := make([]Host, len(top.Hosts))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(p.concurrency)
	for i, host := range top.Hosts {
		i, host := i, host
		g.Go(func() error {
			done := controller.Step(gctx, p.Name(), "host", host)
			h, err := p.provisioner.EnsureHost(gctx, env, top, host)
			done(err)
			if err != nil {
				return fmt.Errorf("vms: host %s: %w", host, err)
			}
			results[i] = h
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		// Report what did converge before failing: the controller folds these in
		// even on the error path, so a stuck host does not hide its siblings.
		return controller.Result{Objects: observedObjects(results)}, err
	}

	objects := observedObjects(results)
	hostsReady := true
	for _, obj := range objects {
		if obj.Address == "" || !isPoweredOn(obj) {
			hostsReady = false
		}
	}

	if !hostsReady {
		return controller.Result{Objects: objects, RequeueAfter: retryInterval}, nil
	}

	// Only once every host the spec names is up: a removal waits behind a host
	// that is still cloning, which is the safe order — this deletes VMs.
	pruneDone := controller.Step(ctx, p.Name(), "prune", "")
	_, err = p.provisioner.PruneHosts(ctx, env, top)
	pruneDone(err)
	if err != nil {
		return controller.Result{Objects: objects}, fmt.Errorf("vms: prune: %w", err)
	}
	return controller.Result{Objects: objects, Done: true}, nil
}

// observedObjects renders the hosts this pass saw. It is the phase's only output
// channel: status belongs to the controller (design §5.4).
func observedObjects(results []Host) []v1alpha1.ObservedObject {
	objects := make([]v1alpha1.ObservedObject, 0, len(results))
	for _, h := range results {
		if h.Name == "" && h.ManagedObjectID == "" {
			continue
		}
		obj := v1alpha1.ObservedObject{
			Kind:            "VirtualMachine",
			Name:            h.Name,
			ManagedObjectID: h.ManagedObjectID,
			Address:         h.Address,
		}
		obj.Conditions = []metav1.Condition{{
			Type:               "PoweredOn",
			Status:             conditionStatus(h.PoweredOn),
			Reason:             poweredOnReason(h.PoweredOn),
			Message:            fmt.Sprintf("%s power state", h.Name),
			LastTransitionTime: metav1.Now(),
		}, {
			Type:               "AddressKnown",
			Status:             conditionStatus(h.Address != ""),
			Reason:             addressReason(h.Address, h.AddressNote),
			Message:            addressMessage(h.Address, h.AddressNote),
			LastTransitionTime: metav1.Now(),
		}}
		objects = append(objects, obj)
	}
	return objects
}

// addressMessage explains a missing address, or names the one that exists.
func addressMessage(address, note string) string {
	if address != "" {
		return "address " + address
	}
	if note != "" {
		return note
	}
	return "no address yet"
}

func addressReason(address, note string) string {
	if address != "" {
		return "Known"
	}
	if note != "" {
		return "NoLease"
	}
	return "Waiting"
}

// isPoweredOn reads the PoweredOn condition back off the object.
func isPoweredOn(o v1alpha1.ObservedObject) bool {
	for _, c := range o.Conditions {
		if c.Type == "PoweredOn" {
			return c.Status == metav1.ConditionTrue
		}
	}
	return false
}

// Delete removes the hosts, newest first. The nested vCenter is a guest of them
// and is torn down by its own phase, which runs after this one in reverse order.
func (p *Phase) Delete(ctx context.Context, env *v1alpha1.NestedEnvironment, scope *controller.DeleteScope) error {
	if p.provisioner == nil {
		return nil
	}
	if controller.Targetless(env) {
		// The spec predates spec.deploymentTarget, so there is no inventory to
		// look the hosts up in. They are still ours to reclaim, by name and owner
		// annotation, through the hosting vCenter (design §8).
		done := controller.Step(ctx, p.Name(), "reclaim", "")
		err := p.provisioner.Reclaim(ctx, env)
		done(err)
		if err != nil {
			return fmt.Errorf("vms: %w", err)
		}
		return nil
	}
	hosts := hostsFromScope(env, scope)
	for i := len(hosts) - 1; i >= 0; i-- {
		done := controller.Step(ctx, p.Name(), "delete host", hosts[i])
		err := p.provisioner.DeleteHost(ctx, env, scope, hosts[i])
		done(err)
		if err != nil {
			return fmt.Errorf("vms: delete host %s: %w", hosts[i], err)
		}
	}
	return nil
}

// hostsFromScope prefers the derived topology, and falls back to the names the
// environment reported, so teardown works even when the spec is invalid.
func hostsFromScope(env *v1alpha1.NestedEnvironment, scope *controller.DeleteScope) []string {
	if scope != nil && scope.Topology != nil && len(scope.Topology.Hosts) > 0 {
		return scope.Topology.Hosts
	}
	var hosts []string
	for _, o := range env.Status.Objects {
		if o.Kind == "VirtualMachine" && o.Name != env.Name+platform.VCenterVMSuffix {
			hosts = append(hosts, o.Name)
		}
	}
	return hosts
}

func conditionStatus(ok bool) metav1.ConditionStatus {
	if ok {
		return metav1.ConditionTrue
	}
	return metav1.ConditionFalse
}

func poweredOnReason(ok bool) string {
	if ok {
		return "PoweredOn"
	}
	return "PoweredOff"
}

var _ controller.Phase = (*Phase)(nil)
