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

// Package vcenter deploys the nested vCenter appliance and reports what the CI
// step needs out of status: its address and its CA certificate.
package vcenter

import (
	"context"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/jcpowermac/nested-provisioner/api/v1alpha1"
	"github.com/jcpowermac/nested-provisioner/internal/controller"
	"github.com/jcpowermac/nested-provisioner/internal/platform"
)

const (
	// retryInterval is how soon a booting appliance is looked at again. A vCenter
	// takes several minutes to answer, so this is deliberately not aggressive.
	retryInterval = 30 * time.Second
)

// Appliance is the observed state of the nested vCenter.
type Appliance struct {
	Name      string
	Address   string
	CACert    string
	PoweredOn bool
	// Ready means the vCenter API answered, not merely that the VM is running.
	Ready bool
}

// Provisioner is the vSphere surface this phase needs.
type Provisioner interface {
	// EnsureVCenter deploys the appliance with its vApp properties and reports
	// whether its API is answering yet. It must not block.
	EnsureVCenter(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) (Appliance, error)
	// DeleteVCenter removes the appliance. It must be idempotent.
	DeleteVCenter(ctx context.Context, env *v1alpha1.NestedEnvironment, scope *controller.DeleteScope) error
}

// Phase deploys the nested vCenter.
type Phase struct {
	provisioner Provisioner
	requeue     time.Duration
}

// New returns the vcenter phase.
func New(p Provisioner) *Phase {
	return &Phase{provisioner: p, requeue: retryInterval}
}

// Name is the condition reason CI sees.
func (p *Phase) Name() string { return "vcenter" }

// Reconcile deploys the appliance once the hosts exist, and only reports Done
// when the API answers and the certificate is in hand: the step copies both into
// $SHARED_DIR, and half of them is useless to the installer.
func (p *Phase) Reconcile(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) (controller.Result, error) {
	if p.provisioner == nil {
		return controller.Result{}, fmt.Errorf("vcenter: no provisioner configured")
	}

	applianceName := env.Name + platform.VCenterVMSuffix
	done := controller.Step(ctx, p.Name(), "appliance", applianceName)
	appliance, err := p.provisioner.EnsureVCenter(ctx, env, top)
	done(err)
	if err != nil {
		return controller.Result{}, fmt.Errorf("vcenter: %w", err)
	}

	obj := v1alpha1.ObservedObject{
		Kind: "VirtualMachine",
		Name: appliance.Name,
		// The appliance has no MoID in the phase's observation: it is reported by
		// name, which is also what teardown deletes by.
		Address: appliance.Address,
	}
	obj.Conditions = []metav1.Condition{{
		Type:               "PoweredOn",
		Status:             conditionStatus(appliance.PoweredOn),
		Reason:             poweredOnReason(appliance.PoweredOn),
		Message:            "vCenter appliance",
		LastTransitionTime: metav1.Now(),
	}}
	obj.Conditions = append(obj.Conditions, metav1.Condition{
		Type:               "APIReady",
		Status:             conditionStatus(appliance.Ready),
		Reason:             apiReadyReason(appliance.Ready),
		Message:            "vCenter API answers",
		LastTransitionTime: metav1.Now(),
	})

	result := controller.Result{Objects: []v1alpha1.ObservedObject{obj}}

	// Both values are required by the step; neither alone is Done.
	if !appliance.Ready || appliance.Address == "" || appliance.CACert == "" {
		result.RequeueAfter = p.requeue
		return result, nil
	}

	result.VCenter = &v1alpha1.ObservedVCenter{
		// The installer dials the address; the step converts it to a PTR record.
		Server:  appliance.Address,
		Address: appliance.Address,
		CACert:  appliance.CACert,
	}

	// The appliance can regenerate its certificate during first boot, so a read
	// can be the pre-regeneration bundle (design Appendix A row 11): publish what
	// was read, but report Done only once a second pass reads the same bundle. A
	// later regeneration is picked up the same way, one requeue later.
	if env.Status.VCenter == nil || env.Status.VCenter.CACert != appliance.CACert {
		result.RequeueAfter = p.requeue
		return result, nil
	}

	result.Done = true
	return result, nil
}

// Delete removes the appliance. It runs before the host phase's teardown,
// because the hosts are its guests.
func (p *Phase) Delete(ctx context.Context, env *v1alpha1.NestedEnvironment, scope *controller.DeleteScope) error {
	if p.provisioner == nil {
		return nil
	}
	if controller.Targetless(env) {
		// Without a placement the appliance cannot be named in an inventory, so the
		// vms phase reclaims its VM by name and owner annotation instead (design §8).
		return &controller.Skipped{Reason: "spec.deploymentTarget is empty, so the appliance cannot be looked up; the vms phase reclaims its VM by owner annotation"}
	}
	done := controller.Step(ctx, p.Name(), "delete", env.Name+platform.VCenterVMSuffix)
	err := p.provisioner.DeleteVCenter(ctx, env, scope)
	done(err)
	if err != nil {
		return fmt.Errorf("vcenter: delete: %w", err)
	}
	return nil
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

func apiReadyReason(ok bool) string {
	if ok {
		return "APIAvailable"
	}
	return "APINotAvailable"
}

var _ controller.Phase = (*Phase)(nil)
