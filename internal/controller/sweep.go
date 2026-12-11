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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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
// owner annotation AND the job namespace the VM itself records is gone. That
// namespace comes from the nested.openshift.io/job-namespace annotation, never
// from the owner name, and a VM that does not record one is left alone. One
// job's sweep must never tear down another job's live nested vCenter, so the
// annotations alone are never enough.
type Sweeper struct {
	Client client.Client
	// Cache holds one connection per hosting vCenter, shared with the
	// reconciler so a sweep never opens a second session to the same endpoint.
	Cache *vsphere.Cache
	// Namespace holds the environments and the credentials Secret. The gates are
	// scoped to it: a same-named environment elsewhere says nothing about this
	// one (design §13.6).
	Namespace string
	// SecretName is the hosting vCenter credential Secret, holding
	// "<vcenter>.username"/"<vcenter>.password" per vCenter. The CRs that named
	// it may be gone, so the sweep takes it from configuration (design §13.6),
	// and its key set is the sweep's blast radius: those are the only vCenters
	// it will scan.
	SecretName string
	// Interval is how often a pass runs. Zero or less disables the sweep.
	Interval time.Duration
}

// Swept is what one pass did.
type Swept struct {
	// Destroyed names the VMs this pass reclaimed, "<owner>/<vm>".
	Destroyed []string
	// Unreachable names what the pass could not touch and why. Two kinds land
	// here: a VM that failed to destroy, after which the pass continues, and a
	// target or namespace that could not be read, which aborts the pass so
	// nothing is destroyed at all.
	Unreachable []string
	// Skipped names one owner per entry: the pass refused to judge it because its
	// VMs do not agree on a job namespace. Only that owner is left alone, an
	// unknown namespace is not an absent one, and the rest of the pass continues
	// (design §14.6).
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

// sweepOnce does one pass: scan the inventories the credential Secret names, and
// destroy the owner-annotated VMs whose environment and job namespace are both
// gone.
//
// Nothing is destroyed in a pass that could not read part of the inventory: a
// skipped vCenter or datacenter hides half of a split-owner's VMs, and sweeping
// the half that was visible would destroy a nestedenvironment that is still in
// use.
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

	var secret corev1.Secret
	if err := s.Client.Get(ctx, types.NamespacedName{Name: s.SecretName, Namespace: s.Namespace}, &secret); err != nil {
		return swept, fmt.Errorf("sweep: get secret %q: %w", s.SecretName, err)
	}
	// Credentials are resolved per target: one cloud-provider secret holds a pair
	// per vCenter, keyed by that vCenter's name, so the server being scanned picks
	// the pair.
	credentials := func(server string) (vsphere.Config, error) {
		key := vsphere.CredentialKey(server)
		cfg := vsphere.Config{
			// The key is a bare host:port — govmomi defaults that to https, which
			// is the only scheme a vCenter serves. CredentialKey also strips any
			// userinfo, so a key spelled with credentials cannot bypass the Secret.
			URL:      vsphere.CredentialKey(server),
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
	var unscannable []string
	// The Secret's key set is the inventory, so a password without a username is a
	// vCenter this pass will scan nothing in. Say which key, or the omission is
	// invisible: the pass looks complete and covers less than the Secret suggests.
	servers, orphaned := serversIn(&secret)
	for _, key := range orphaned {
		log.Info("credential Secret has a password with no username: that vCenter is not scanned", "key", key)
	}

	for _, server := range servers {
		cfg, err := credentials(server)
		if err != nil {
			unscannable = append(unscannable, fmt.Sprintf("%s: %v", server, err))
			log.Info("cannot use the credentials for a vCenter", "server", server, "error", err.Error())
			continue
		}
		c, err := s.Cache.Get(ctx, cfg)
		if err != nil {
			unscannable = append(unscannable, fmt.Sprintf("%s: connect: %v", server, err))
			log.Info("cannot reach vCenter", "server", server, "error", err.Error())
			continue
		}
		datacenters, err := c.Finder().DatacenterList(ctx, "*")
		if err != nil {
			unscannable = append(unscannable, fmt.Sprintf("%s: list datacenters: %v", server, err))
			continue
		}
		names := make([]string, 0, len(datacenters))
		for _, dc := range datacenters {
			names = append(names, dc.Name())
		}
		// Deterministic order, so a pass is reproducible and a test can rely on it.
		sort.Strings(names)
		for _, datacenter := range names {
			target := scanTarget{server: server, datacenter: datacenter}
			vms, err := s.vmsIn(ctx, c, datacenter)
			if err != nil {
				unscannable = append(unscannable, fmt.Sprintf("%s/%s: %v", server, datacenter, err))
				continue
			}
			for _, obj := range vms {
				ownership, err := vm.OwnershipOf(ctx, obj)
				if err != nil {
					unscannable = append(unscannable, fmt.Sprintf("%s/%s: %v", server, obj.Name(), err))
					continue
				}
				if strings.TrimSpace(ownership.Owner) == "" {
					// Never touched: an unannotated VM may belong to another job,
					// and nothing proves this operator created it (design §8).
					continue
				}
				owners[ownership.Owner] = append(owners[ownership.Owner],
					&candidate{vm: obj, target: target, jobNamespace: ownership.JobNamespace})
			}
		}
	}
	if len(unscannable) > 0 {
		// Global: this aborts the whole pass and nothing is destroyed, unlike
		// Skipped, which leaves one owner alone and keeps going.
		swept.Unreachable = append(swept.Unreachable, unscannable...)
		log.Info("not sweeping anything this pass: part of the inventory could not be scanned", "objects", unscannable)
		return swept, nil
	}

	names := make([]string, 0, len(owners))
	for owner := range owners {
		names = append(names, owner)
	}
	sort.Strings(names)

	// Every owner's fate is decided before anything is destroyed: an unreadable
	// namespace anywhere means the pass destroys nothing, because a lookup that
	// failed cannot tell a live job from a finished one.
	var doomed []string
	for _, owner := range names {
		if environments[owner] {
			log.V(1).Info("skipping VMs of a live environment", "owner", owner)
			continue
		}
		// The job namespace is read from the VM, never inferred from the owner
		// name: the owner name says nothing about which CI job owns it. A VM that
		// does not record one leaves the gate unproven, which fails closed.
		jobNamespace, why := candidateJobNamespace(owners[owner])
		if jobNamespace == "" {
			// Per owner: this owner is left alone, the other owners are still judged
			// and may be swept.
			swept.Skipped = append(swept.Skipped, fmt.Sprintf("%s: %s", owner, why))
			log.Info("not sweeping one owner: its job namespace is unknown, the pass continued for the other owners", "owner", owner, "reason", why)
			continue
		}
		alive, err := s.jobNamespaceExists(ctx, jobNamespace)
		if err != nil {
			// Global: the gate cannot be decided for anyone, so this aborts the pass
			// and nothing is destroyed.
			swept.Unreachable = append(swept.Unreachable, fmt.Sprintf("%s: namespace %q: %v", owner, jobNamespace, err))
			log.Info("not sweeping anything this pass: cannot read the job namespace", "owner", owner, "namespace", jobNamespace, "error", err.Error())
			return swept, nil
		}
		if alive {
			log.V(1).Info("skipping VMs of a live job namespace", "owner", owner, "namespace", jobNamespace)
			continue
		}
		doomed = append(doomed, owner)
	}

	for _, owner := range doomed {
		for _, ref := range owners[owner] {
			if err := vm.Destroy(ctx, ref.vm); err != nil {
				// One VM only: the pass keeps going and reports it here.
				swept.Unreachable = append(swept.Unreachable, fmt.Sprintf("%s/%s: %v", owner, ref.vm.Name(), err))
				log.Info("cannot destroy one orphaned VM, the pass continued", "owner", owner, "vm", ref.vm.Name(), "error", err.Error())
				continue
			}
			swept.Destroyed = append(swept.Destroyed, owner+"/"+ref.vm.Name())
			log.Info("destroyed orphaned nested VM",
				"owner", owner, "vm", ref.vm.Name(), "jobNamespace", ref.jobNamespace,
				"server", ref.target.server, "datacenter", ref.target.datacenter)
		}
	}
	return swept, nil
}

// vmsIn lists the nested VMs of one datacenter. A datacenter this operator never
// cloned into has no folder, which is not a target the pass failed to read.
func (s *Sweeper) vmsIn(ctx context.Context, c *vsphere.Client, datacenter string) ([]*object.VirtualMachine, error) {
	finder, err := c.FinderAt(ctx, datacenter)
	if err != nil {
		return nil, err
	}
	// Relative to the datacenter's vm folder, which is what a pinned finder
	// resolves paths against.
	vms, err := finder.VirtualMachineList(ctx, platform.FolderName+"/*")
	if err != nil {
		if isNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("list VMs: %w", err)
	}
	return vms, nil
}

// jobNamespaceExists reports whether the CI job namespace is still there. A
// NotFound is the only answer that lets the sweep destroy anything; any other
// failure leaves the question open, which fails closed.
func (s *Sweeper) jobNamespaceExists(ctx context.Context, name string) (bool, error) {
	var ns corev1.Namespace
	if err := s.Client.Get(ctx, types.NamespacedName{Name: name}, &ns); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// serversIn is the sweep's inventory: every vCenter the credential Secret holds a
// pair for, sorted, plus the password keys that name no username so the caller
// can warn about them. The Secret's key set is the blast radius — those are the
// only vCenters this pass will look in, and nothing else knows where the operator
// has been.
func serversIn(secret *corev1.Secret) (servers, orphanedPasswords []string) {
	for key := range secret.Data {
		server, ok := strings.CutSuffix(key, ".username")
		if !ok {
			server, isPassword := strings.CutSuffix(key, ".password")
			if _, paired := secret.Data[server+".username"]; isPassword && !paired {
				orphanedPasswords = append(orphanedPasswords, key)
			}
			continue
		}
		if strings.TrimSpace(server) == "" {
			continue
		}
		servers = append(servers, server)
	}
	sort.Strings(servers)
	sort.Strings(orphanedPasswords)
	return servers, orphanedPasswords
}

// candidate pairs a candidate VM with the inventory it was found in, so a log
// line says which vCenter it came from, and with the job namespace its own
// annotation records.
type candidate struct {
	vm           *object.VirtualMachine
	target       scanTarget
	jobNamespace string
}

// candidateJobNamespace returns the one job namespace the owner's VMs record, or
// "" plus the reason the pass cannot tell. Both "no annotation" and "two answers"
// land here: the namespace is the second gate, so an environment is swept only
// when every VM it left behind agrees which one to check.
func candidateJobNamespace(candidates []*candidate) (string, string) {
	namespace := ""
	for _, ref := range candidates {
		got := strings.TrimSpace(ref.jobNamespace)
		if got == "" {
			return "", fmt.Sprintf("%s does not record a job namespace", ref.vm.Name())
		}
		if namespace != "" && got != namespace {
			return "", fmt.Sprintf("its VMs record different job namespaces: %s and %s", namespace, got)
		}
		namespace = got
	}
	return namespace, ""
}

// isNotFound reports a finder not-found, which is the only lookup failure that
// means "nothing here".
func isNotFound(err error) bool {
	var notFound *find.NotFoundError
	var defNotFound *find.DefaultNotFoundError
	return errors.As(err, &notFound) || errors.As(err, &defNotFound)
}
