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
	"sort"
	"strings"
	"time"

	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/object"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/jcpowermac/nested-provisioner/api/v1alpha1"
	"github.com/jcpowermac/nested-provisioner/internal/platform"
	"github.com/jcpowermac/nested-provisioner/internal/vsphere"
	"github.com/jcpowermac/nested-provisioner/internal/vsphere/vm"
)

// Sweeper reclaims nested VMs whose NestedEnvironment is gone: the finalizer is
// bounded (design §14.5), so an unreachable vCenter, a force-finalized namespace
// or a deleted CR can leave VMs behind. It runs on a timer instead of a watch
// because what it looks for does not exist: there is no object to watch.
//
// Two gates must both pass before anything is destroyed (design §14.6). A VM is
// swept only when no NestedEnvironment in this namespace is named after its
// owner annotation AND the lease the VM itself names is gone: the name comes
// from the nested.openshift.io/lease annotation, never from the owner name, and
// a VM that names no lease is left alone. One job's sweep must never tear down
// another job's live nested vCenter, so the annotations alone are never enough.
type Sweeper struct {
	Client client.Client
	// Cache holds one connection per hosting vCenter, shared with the
	// reconciler so a sweep never opens a second session to the same endpoint.
	Cache *vsphere.Cache
	// Namespace holds the environments, their Leases and the credentials
	// Secret. The gates are scoped to it: a same-named environment elsewhere
	// says nothing about this one (design §13.6).
	Namespace string
	// SecretName is the hosting vCenter credential Secret, keys `username` and
	// `password`. The CR that named it may be gone, so the sweep takes it from
	// configuration (design §13.6).
	SecretName string
	// Interval is how often a pass runs. Zero or less disables the sweep.
	Interval time.Duration
}

// Swept is what one pass did.
type Swept struct {
	// Destroyed names the VMs this pass reclaimed, "<owner>/<vm>".
	Destroyed []string
	// Unreachable names what the pass could not touch and why: a connection, a
	// datacenter or a VM that failed. Never fatal to the pass.
	Unreachable []string
	// Skipped names the owners the pass refused to judge because their VMs do
	// not agree on a lease name. They are left alone: an unknown lease is not
	// an absent one (design §14.6).
	Skipped []string
}

// scanTarget is one inventory this pass looks in.
type scanTarget struct {
	server     string
	datacenter string
}

// Start runs a pass every Interval until ctx is cancelled. It is a
// manager.Runnable, not a controller: the sweep has no object to watch.
func (s *Sweeper) Start(ctx context.Context) error {
	if s.Interval <= 0 || s.Namespace == "" {
		// No namespace means the manager watches every one, and the two gates
		// are only meaningful inside a single namespace: stay off rather than
		// decide by a name that may collide across namespaces.
		return nil
	}
	log := logf.FromContext(ctx).WithName("sweep")
	ticker := time.NewTicker(s.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			swept, err := s.sweepOnce(ctx)
			if err != nil {
				// INFO, not ERROR: an unreachable vCenter is not a bug, and ERROR is
				// where zap attaches the stack trace that buries the message.
				log.Info("sweep pass failed", "error", err.Error())
				continue
			}
			if len(swept.Destroyed) > 0 {
				log.Info("swept orphaned nested VMs", "vms", swept.Destroyed)
			}
			if len(swept.Unreachable) > 0 {
				log.Info("sweep could not reach everything", "objects", swept.Unreachable)
			}
		}
	}
}

// sweepOnce does one pass: find the inventories the live leases name, and
// destroy the owner-annotated VMs in them whose environment and lease are both
// gone. A failure on one object is recorded and the pass continues, so one dead
// vCenter cannot stop every other leak from being reclaimed.
func (s *Sweeper) sweepOnce(ctx context.Context) (Swept, error) {
	log := logf.FromContext(ctx).WithName("sweep")
	var swept Swept

	// Both gates are evaluated against one snapshot of the namespace, so a CR
	// created mid-pass cannot be missed between two lookups.
	var envs v1alpha1.NestedEnvironmentList
	if err := s.Client.List(ctx, &envs, client.InNamespace(s.Namespace)); err != nil {
		return swept, fmt.Errorf("sweep: list environments: %w", err)
	}
	environments := make(map[string]bool, len(envs.Items))
	for i := range envs.Items {
		environments[envs.Items[i].Name] = true
	}

	var leases unstructured.UnstructuredList
	leases.SetGroupVersionKind(vsphere.LeaseGVK.GroupVersion().WithKind("LeaseList"))
	if err := s.Client.List(ctx, &leases, client.InNamespace(s.Namespace)); err != nil {
		return swept, fmt.Errorf("sweep: list leases: %w", err)
	}
	leased := make(map[string]bool, len(leases.Items))
	var targets []scanTarget
	seen := map[scanTarget]bool{}
	for i := range leases.Items {
		lease := &leases.Items[i]
		leased[lease.GetName()] = true
		placement := vsphere.LeasePlacement(lease)
		target := scanTarget{server: placement.Server, datacenter: placement.Datacenter}
		if target.server == "" || target.server == "pending" || target.datacenter == "" {
			continue
		}
		if !seen[target] {
			seen[target] = true
			targets = append(targets, target)
		}
	}
	// Deterministic order, so a pass is reproducible and a test can rely on it.
	sort.Slice(targets, func(i, j int) bool {
		if targets[i].server != targets[j].server {
			return targets[i].server < targets[j].server
		}
		return targets[i].datacenter < targets[j].datacenter
	})

	var secret corev1.Secret
	if err := s.Client.Get(ctx, types.NamespacedName{Name: s.SecretName, Namespace: s.Namespace}, &secret); err != nil {
		return swept, fmt.Errorf("sweep: get secret %q: %w", s.SecretName, err)
	}
	// Credentials are resolved per target: one cloud-provider secret holds a pair
	// per vCenter, keyed by that vCenter's name, so the server being scanned picks
	// the pair. A target with no credentials is reported, not fatal, so one
	// unreadable vCenter does not stall the reclaim of another.
	credentials := func(server string) (vsphere.Config, error) {
		key := vsphere.CredentialKey(server)
		cfg := vsphere.Config{
			URL:      server,
			Username: string(secret.Data[key+".username"]),
			Password: string(secret.Data[key+".password"]),
			Insecure: true,
		}
		if cfg.Username == "" || cfg.Password == "" {
			return cfg, fmt.Errorf("secret %q has no credentials for %q: expected %q and %q",
				s.SecretName, key, key+".username", key+".password")
		}
		return cfg, nil
	}

	// Candidates are collected per owner before anything is destroyed, so the
	// gates are decided once per environment rather than once per VM: an
	// environment with four hosts is one decision, not four.
	owners := map[string][]*candidate{}
	for _, target := range targets {
		cfg, err := credentials(target.server)
		if err != nil {
			swept.Unreachable = append(swept.Unreachable, fmt.Sprintf("%s: %v", target.server, err))
			log.Info("cannot use the credentials for a vCenter", "server", target.server, "error", err.Error())
			continue
		}
		c, err := s.Cache.Get(ctx, cfg)
		if err != nil {
			swept.Unreachable = append(swept.Unreachable, fmt.Sprintf("%s: connect: %v", target.server, err))
			log.Info("cannot reach vCenter", "server", target.server, "error", err.Error())
			continue
		}
		finder, err := c.FinderAt(ctx, target.datacenter)
		if err != nil {
			swept.Unreachable = append(swept.Unreachable, fmt.Sprintf("%s/%s: %v", target.server, target.datacenter, err))
			continue
		}
		// Relative to the datacenter's vm folder, which is what a pinned finder
		// resolves paths against.
		vms, err := finder.VirtualMachineList(ctx, platform.FolderName+"/*")
		if err != nil {
			// No folder means this environment never got as far as cloning;
			// any other failure is recorded so a broken vCenter is visible.
			if isNotFound(err) {
				continue
			}
			swept.Unreachable = append(swept.Unreachable, fmt.Sprintf("%s/%s: list VMs: %v", target.server, target.datacenter, err))
			continue
		}
		for _, obj := range vms {
			ownership, err := vm.OwnershipOf(ctx, obj)
			if err != nil {
				swept.Unreachable = append(swept.Unreachable, fmt.Sprintf("%s/%s: %v", target.server, obj.Name(), err))
				continue
			}
			if strings.TrimSpace(ownership.Owner) == "" {
				// Never touched: an unannotated VM may belong to another job,
				// and nothing proves this operator created it (design §8).
				continue
			}
			owners[ownership.Owner] = append(owners[ownership.Owner],
				&candidate{vm: obj, target: target, lease: ownership.Lease})
		}
	}

	names := make([]string, 0, len(owners))
	for owner := range owners {
		names = append(names, owner)
	}
	sort.Strings(names)

	for _, owner := range names {
		if environments[owner] {
			log.V(1).Info("skipping VMs of a live environment", "owner", owner)
			continue
		}
		// The lease is read from the VM, never inferred from the owner name: in
		// CI a Lease is named from LEASED_RESOURCE, not after the environment, so
		// the owner name says nothing about whether the scope is still held.
		// A VM that does not name its lease leaves the scope unproven, which
		// fails closed.
		lease, why := candidateLease(owners[owner])
		if lease == "" {
			msg := fmt.Sprintf("%s: %s", owner, why)
			swept.Skipped = append(swept.Skipped, msg)
			log.Info("not sweeping: the lease is unknown", "owner", owner, "reason", why)
			continue
		}
		if leased[lease] {
			log.V(1).Info("skipping VMs of a leased scope", "owner", owner, "lease", lease)
			continue
		}
		for _, ref := range owners[owner] {
			if err := vm.Destroy(ctx, ref.vm); err != nil {
				swept.Unreachable = append(swept.Unreachable, fmt.Sprintf("%s/%s: %v", owner, ref.vm.Name(), err))
				log.Info("cannot destroy orphaned VM", "owner", owner, "vm", ref.vm.Name(), "error", err.Error())
				continue
			}
			swept.Destroyed = append(swept.Destroyed, owner+"/"+ref.vm.Name())
			log.Info("destroyed orphaned nested VM",
				"owner", owner, "vm", ref.vm.Name(), "lease", lease,
				"server", ref.target.server, "datacenter", ref.target.datacenter)
		}
	}
	return swept, nil
}

// candidate pairs a candidate VM with the inventory it was found in, so a log
// line says which vCenter it came from, and with the lease its own annotation
// names.
type candidate struct {
	vm     *object.VirtualMachine
	target scanTarget
	lease  string
}

// candidateLease returns the one lease the owner's VMs name, or "" plus the
// reason the pass cannot tell. Both "no annotation" and "two answers" land here:
// the lease name is the only proof the scope is free, so an environment is swept
// only when every VM it left behind agrees which lease to check.
func candidateLease(candidates []*candidate) (string, string) {
	lease := ""
	for _, ref := range candidates {
		got := strings.TrimSpace(ref.lease)
		if got == "" {
			return "", fmt.Sprintf("%s does not name a lease", ref.vm.Name())
		}
		if lease != "" && got != lease {
			return "", fmt.Sprintf("its VMs name different leases: %s and %s", lease, got)
		}
		lease = got
	}
	return lease, ""
}

// isNotFound reports a finder not-found, which is the only lookup failure that
// means "nothing here".
func isNotFound(err error) bool {
	var notFound *find.NotFoundError
	var defNotFound *find.DefaultNotFoundError
	return errors.As(err, &notFound) || errors.As(err, &defNotFound)
}
