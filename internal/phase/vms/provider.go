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

package vms

import (
	"context"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/vim25"

	"github.com/jcpowermac/nested-provisioner/api/v1alpha1"
	"github.com/jcpowermac/nested-provisioner/internal/controller"
	"github.com/jcpowermac/nested-provisioner/internal/platform"
	"github.com/jcpowermac/nested-provisioner/internal/vsphere"
	"github.com/jcpowermac/nested-provisioner/internal/vsphere/ensure"
	"github.com/jcpowermac/nested-provisioner/internal/vsphere/vm"
)

// VSphereProvisioner is the real Provisioner: it resolves the credential Secret
// and drives ensure/ and vm/ over a cached connection.
type VSphereProvisioner struct {
	// Client reads the credential Secret.
	Client client.Client
	// Cache holds one vCenter connection per endpoint.
	Cache *vsphere.Cache
	// Folder is the VM folder under the datacenter.
	Folder string
}

// NewVSphereProvisioner returns the real provisioner.
func NewVSphereProvisioner(c client.Client, cache *vsphere.Cache) *VSphereProvisioner {
	return &VSphereProvisioner{Client: c, Cache: cache, Folder: "vm/" + platform.FolderName}
}

// CloneSpecFor builds the clone for one host.
//
// Placement comes from spec.deploymentTarget (target): the spec's failureDomain
// datacenter and cluster are the ones this operator creates *inside* the nested
// vCenter, which does not exist when the hosts are cloned. Using those names here
// would ask the hosting vCenter for a datacenter that is not there yet. Hardware
// comes from spec.sizing and spec.hosts[].sizing: the deployment target says
// where the host goes, never how big it is.
func CloneSpecFor(env *v1alpha1.NestedEnvironment, top *platform.Topology, target vsphere.Target, host string, folder string) (vm.CloneSpec, error) {
	if target.Datacenter == "" {
		return vm.CloneSpec{}, fmt.Errorf("vms: deploymentTarget names no datacenter to place host %q in", host)
	}
	if target.Cluster == "" {
		return vm.CloneSpec{}, fmt.Errorf("vms: deploymentTarget names no cluster to place host %q in", host)
	}
	networks := target.Networks
	sizing := top.SizingFor(host)
	return vm.CloneSpec{
		Name:           host,
		TemplatePath:   TemplateName(env.Spec.Media.ESXi.OVFURL, target.Cluster),
		Datacenter:     target.Datacenter,
		Cluster:        target.Cluster,
		Datastore:      target.Datastore,
		Owner:          env.Name,
		Lease:          env.Spec.Lease.Name,
		JobNamespace:   env.Labels[controller.JobNamespaceLabel],
		Folder:         folder,
		CPUs:           sizing.CPUs,
		CoresPerSocket: sizing.CPUs,
		MemoryMiB:      int64(sizing.MemoryMiB),
		NestedHV:       true,
		Networks:       networks,
		DiskUnit:       2,
		DiskBytes:      int64(sizing.DiskGiB) * 1024 * 1024 * 1024,
	}, nil
}

// EnsureFolder creates the VM folder if it is missing, under the hosting datacenter.
func (p *VSphereProvisioner) EnsureFolder(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) error {
	c, err := p.connect(ctx, env)
	if err != nil {
		return err
	}
	target, err := p.target(ctx, env)
	if err != nil {
		return err
	}
	datacenter := target.Datacenter
	if datacenter == "" {
		return fmt.Errorf("vms: deploymentTarget names no datacenter")
	}
	if _, err := ensure.EnsureFolder(ctx, c.Client, c.Finder(), datacenter, platform.FolderName); err != nil {
		return err
	}
	return nil
}

// EnsureHost converges one ESXi host and reports what it observed. It never
// blocks: a host that is powered on but has no address yet is reported with an
// empty address, and the phase requeues.
func (p *VSphereProvisioner) EnsureHost(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology, host string) (Host, error) {
	c, cfg, err := p.connectWithConfig(ctx, env)
	if err != nil {
		return Host{}, err
	}

	target, err := p.target(ctx, env)
	if err != nil {
		return Host{}, err
	}

	spec, err := CloneSpecFor(env, top, target, host, p.Folder)
	if err != nil {
		return Host{}, err
	}

	cloned, _, err := p.deployHost(ctx, c.Client, c.Finder(), env, target, spec)
	if err != nil {
		return Host{}, p.maybeAuth(ctx, cfg, err)
	}

	// Hardware is applied explicitly: an OVF deploy keeps the OVF's own spec, and a
	// clone does not always carry ours.
	if err := vm.ApplyHardware(ctx, cloned, spec); err != nil {
		return Host{}, p.maybeAuth(ctx, cfg, err)
	}

	// Unit 2 does not exist on the template, so it is added here rather than
	// silently skipped: a nested ESXi with no data disk is useless.
	if err := vm.EnsureDisk(ctx, cloned, 2, spec.DiskBytes); err != nil {
		return Host{}, p.maybeAuth(ctx, cfg, err)
	}

	state, err := vm.State(ctx, cloned)
	if err != nil {
		return Host{}, err
	}
	result := Host{Name: host, ManagedObjectID: cloned.Reference().Value}
	if state != "poweredOn" {
		if err := vm.PowerOn(ctx, cloned); err != nil {
			return Host{}, err
		}
		result.PoweredOn = false // power-on is asynchronous; the next pass sees it
		return result, nil
	}
	result.PoweredOn = true

	address, err := vm.GuestAddress(ctx, cloned)
	if err == nil {
		result.Address = address
	} else {
		result.AddressNote = err.Error()
	}
	return result, nil
}

// deployHost clones the host from the imported template when one exists, and
// deploys it straight from the OVF when it does not. The second path is what makes
// the operator self-contained: it needs no pre-synced template, and it can set the
// vApp properties a clone cannot.
func (p *VSphereProvisioner) deployHost(ctx context.Context, rt *vim25.Client, f *find.Finder, env *v1alpha1.NestedEnvironment, target vsphere.Target, spec vm.CloneSpec) (*object.VirtualMachine, bool, error) {
	deployed, created, err := vm.CloneFromTemplate(ctx, f, spec)
	if err == nil {
		return deployed, created, nil
	}
	// Only a missing template falls back: a permission or connectivity error must
	// surface, not turn into a second, slower failure.
	if !strings.Contains(err.Error(), "not found") {
		return nil, false, err
	}
	ovfSpec := vm.OVFSpec{
		Name:         spec.Name,
		OVFURL:       env.Spec.Media.ESXi.OVFURL,
		Datacenter:   spec.Datacenter,
		Cluster:      spec.Cluster,
		Folder:       spec.Folder,
		Datastore:    spec.Datastore,
		Networks:     spec.Networks,
		Owner:        spec.Owner,
		Lease:        env.Spec.Lease.Name,
		JobNamespace: env.Labels[controller.JobNamespaceLabel],
		Properties: map[string]string{
			// The ESXi appliance takes its root password from a vApp property, which
			// only a deploy can set.
			"guestinfo.password": target.Config.Password,
		},
	}
	return vm.DeployFromOvf(ctx, rt, f, ovfSpec)
}

// DeleteHost removes one ESXi host by name. A host that is already gone is
// success, because teardown is retried.
func (p *VSphereProvisioner) DeleteHost(ctx context.Context, env *v1alpha1.NestedEnvironment, _ *controller.DeleteScope, name string) error {
	c, err := p.connect(ctx, env)
	if err != nil {
		return err
	}
	// Pinned to the hosting datacenter: the shared finder's datacenter is whatever
	// the last caller set, and a name lookup without one fails with "please
	// specify a datacenter" (which reads like a missing VM).
	target, err := p.target(ctx, env)
	if err != nil {
		return err
	}
	finder, err := c.FinderAt(ctx, target.Datacenter)
	if err != nil {
		return err
	}
	existing, err := finder.VirtualMachine(ctx, name)
	if err != nil {
		if vmIsNotFound(err) {
			return nil // gone is the goal
		}
		// A transient vCenter failure must not be mistaken for "gone": releasing
		// the finalizer on that would orphan the VM while holding the lease.
		return fmt.Errorf("vms: look up %q: %w", name, err)
	}
	owner, err := vm.OwnerOf(ctx, existing)
	if err != nil {
		return err
	}
	if err := vm.RequireOwner(name, owner, env.Name); err != nil {
		return fmt.Errorf("vms: %w", err)
	}
	if err := vm.Destroy(ctx, existing); err != nil {
		return fmt.Errorf("vms: %w", err)
	}
	return nil
}

// target resolves the credential Secret once, for every call that needs it.
func (p *VSphereProvisioner) target(ctx context.Context, env *v1alpha1.NestedEnvironment) (vsphere.Target, error) {
	return vsphere.ResolveFor(ctx, p.Client, env)
}

// Reclaim destroys this environment's VMs when the spec no longer says which
// vCenter holds them: an environment created before spec.deploymentTarget
// existed. The search is deliberately narrow — only the vCenters the credential
// Secret names, and only VMs called what status recorded (or "<env>-*" when it
// recorded nothing) whose owner annotation is this environment — so a field added
// later cannot leave VMs behind again (design §8).
//
// It returns a remainder, not silence, for anything it refused to delete or could
// not reach.
func (p *VSphereProvisioner) Reclaim(ctx context.Context, env *v1alpha1.NestedEnvironment) error {
	if p.Client == nil {
		return fmt.Errorf("vms: no client configured")
	}
	if p.Cache == nil {
		return fmt.Errorf("vms: no vCenter cache configured")
	}
	name := env.Spec.CredentialsSecret.Name
	var secret corev1.Secret
	if err := p.Client.Get(ctx, types.NamespacedName{Name: name, Namespace: env.Namespace}, &secret); err != nil {
		return fmt.Errorf("vms: get secret %q: %w", name, err)
	}

	servers, orphaned := vsphere.ServersIn(&secret)
	log := logf.FromContext(ctx).WithName("vms")
	for _, key := range orphaned {
		log.Info("credential Secret has a password with no username: that vCenter is not reclaimed in", "key", key)
	}

	isOurs := reclaimNames(env)
	var remain []string
	for _, server := range servers {
		cfg, err := vsphere.CredentialFor(&secret, server)
		if err != nil {
			remain = append(remain, err.Error())
			continue
		}
		c, err := p.Cache.Get(ctx, cfg)
		if err != nil {
			// Unreachable is unknown, not empty: this vCenter may still hold the VMs.
			remain = append(remain, fmt.Sprintf("%s: connect: %v", server, err))
			continue
		}
		remain = append(remain, reclaimInventories(ctx, c, env, server, isOurs)...)
	}
	if len(remain) > 0 {
		return errors.New(strings.Join(remain, "; "))
	}
	return nil
}

// reclaimInventories destroys this environment's VMs in every datacenter of one
// vCenter, and reports what it left behind.
func reclaimInventories(ctx context.Context, c *vsphere.Client, env *v1alpha1.NestedEnvironment, server string, isOurs func(string) bool) []string {
	log := logf.FromContext(ctx)
	datacenters, err := c.Finder().DatacenterList(ctx, "*")
	if err != nil {
		return []string{fmt.Sprintf("%s: list datacenters: %v", server, err)}
	}
	names := make([]string, 0, len(datacenters))
	for _, dc := range datacenters {
		names = append(names, dc.Name())
	}
	// Deterministic order, so a teardown is reproducible and a log line has a place.
	sort.Strings(names)

	var remain []string
	for _, datacenter := range names {
		finder, err := c.FinderAt(ctx, datacenter)
		if err != nil {
			remain = append(remain, fmt.Sprintf("%s/%s: %v", server, datacenter, err))
			continue
		}
		// The nested folder is where every VM this operator creates lives, so a
		// datacenter without one holds nothing of ours.
		vms, err := finder.VirtualMachineList(ctx, platform.FolderName+"/*")
		if err != nil {
			if vmIsNotFound(err) {
				continue
			}
			remain = append(remain, fmt.Sprintf("%s/%s: list VMs: %v", server, datacenter, err))
			continue
		}
		for _, obj := range vms {
			if !isOurs(obj.Name()) {
				continue
			}
			owner, err := vm.OwnerOf(ctx, obj)
			if err != nil {
				remain = append(remain, fmt.Sprintf("%s/%s: %v", server, datacenter, err))
				continue
			}
			// A name match is not proof we created the VM: an unannotated VM may
			// belong to another job, so it is refused and named instead (design §8).
			if err := vm.RequireOwner(obj.Name(), owner, env.Name); err != nil {
				remain = append(remain, fmt.Sprintf("%s/%s: %v", server, datacenter, err))
				continue
			}
			if err := vm.Destroy(ctx, obj); err != nil {
				remain = append(remain, fmt.Sprintf("%s/%s: %v", server, datacenter, err))
				continue
			}
			log.Info("reclaimed a nested VM", "vm", obj.Name(), "server", server, "datacenter", datacenter)
		}
	}
	return remain
}

// reclaimNames is what a VM must be called to be this environment's: the names
// status recorded, or — when it recorded none, as a CR torn down straight after
// creation does — anything starting "<env>-".
func reclaimNames(env *v1alpha1.NestedEnvironment) func(string) bool {
	recorded := map[string]bool{}
	for _, o := range env.Status.Objects {
		if o.Kind == "VirtualMachine" && o.Name != "" {
			recorded[o.Name] = true
		}
	}
	prefix := env.Name + "-"
	return func(name string) bool {
		if len(recorded) == 0 {
			return strings.HasPrefix(name, prefix)
		}
		return recorded[name]
	}
}

func (p *VSphereProvisioner) endpoint(ctx context.Context, env *v1alpha1.NestedEnvironment) (string, error) {
	target, err := p.target(ctx, env)
	if err != nil {
		return "", err
	}
	return target.Config.URL, nil
}

func (p *VSphereProvisioner) credentials(ctx context.Context, env *v1alpha1.NestedEnvironment) (string, string, error) {
	target, err := p.target(ctx, env)
	if err != nil {
		return "", "", err
	}
	return target.Config.Username, target.Config.Password, nil
}

func (p *VSphereProvisioner) datastore(ctx context.Context, env *v1alpha1.NestedEnvironment) (string, error) {
	target, err := p.target(ctx, env)
	if err != nil {
		return "", err
	}
	return target.Datastore, nil
}

// connect returns a cached client for this environment's vCenter.
func (p *VSphereProvisioner) connect(ctx context.Context, env *v1alpha1.NestedEnvironment) (*vsphere.Client, error) {
	c, _, err := p.connectWithConfig(ctx, env)
	return c, err
}

// connectWithConfig also returns the config, so a caller can invalidate the
// cached connection when a call fails for an authentication reason.
func (p *VSphereProvisioner) connectWithConfig(ctx context.Context, env *v1alpha1.NestedEnvironment) (*vsphere.Client, vsphere.Config, error) {
	if p.Cache == nil {
		return nil, vsphere.Config{}, fmt.Errorf("vms: no vCenter cache configured")
	}
	target, err := p.target(ctx, env)
	if err != nil {
		return nil, vsphere.Config{}, err
	}
	cfg := target.Config
	c, err := p.Cache.Get(ctx, cfg)
	if err != nil {
		return nil, cfg, p.maybeAuth(ctx, cfg, err)
	}
	return c, cfg, nil
}

// maybeAuth drops a cached connection when the failure looks like an
// authentication problem, so a rotated credential is retried on the next
// reconcile instead of being served until the TTL expires (design §14.8).
func (p *VSphereProvisioner) maybeAuth(_ context.Context, cfg vsphere.Config, err error) error {
	if err == nil || p.Cache == nil {
		return err
	}
	if isAuthError(err) {
		p.Cache.Invalidate(cfg)
	}
	return err
}

func isAuthError(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "NotAuthenticated") ||
		strings.Contains(msg, "InvalidLogin") ||
		strings.Contains(msg, "incorrect user name or password")
}

// TemplateName is the inventory name of the template to clone, matching what the
// Ansible produced: "<ova basename>-<cluster basename>" (esxinested.yml:37
// clones `{{ esxiova }}-{{ vc_cluster|split('/')|last }}`). The import itself is
// M2 work; M1 requires the template to exist.
func TemplateName(ovfURL, cluster string) string {
	base := path.Base(strings.TrimSuffix(ovfURL, "/"))
	base = strings.TrimSuffix(base, ".ova")
	base = strings.TrimSuffix(base, ".ovf")
	// path.Base("") is ".", so an empty cluster is handled before that call.
	trimmed := strings.TrimSuffix(strings.TrimSpace(cluster), "/")
	if trimmed != "" {
		if name := path.Base(trimmed); name != "." && name != "/" {
			return base + "-" + name
		}
	}
	return base
}

// PruneHosts destroys the hosts this environment owns that spec.hosts no longer
// names. Drift correction for a removal: without it the VM is orphaned forever,
// because teardown only walks the hosts the spec still lists and the GC sweep
// leaves anything whose environment exists.
//
// The folder is the authority, not status.objects: a host that left spec.hosts
// leaves the reported list on the same pass, so a status diff would never see it.
// Returns the names destroyed, so the caller can say what it took.
func (p *VSphereProvisioner) PruneHosts(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) ([]string, error) {
	c, _, err := p.connectWithConfig(ctx, env)
	if err != nil {
		return nil, err
	}
	target, err := p.target(ctx, env)
	if err != nil {
		return nil, err
	}
	finder, err := c.FinderAt(ctx, target.Datacenter)
	if err != nil {
		return nil, err
	}
	refs, err := finder.VirtualMachineList(ctx, p.Folder+"/*")
	if err != nil {
		if vmIsNotFound(err) {
			return nil, nil // no folder yet, so nothing to prune
		}
		return nil, fmt.Errorf("vms: list %q: %w", p.Folder, err)
	}

	found := make([]ownedVM, 0, len(refs))
	for _, ref := range refs {
		ownership, err := vm.OwnershipOf(ctx, ref)
		if err != nil {
			return nil, err
		}
		found = append(found, ownedVM{name: ref.Name(), owner: ownership.Owner, ref: ref})
	}

	var pruned []string
	for _, orphan := range orphanHostVMs(found, top.Hosts, env.Name, env.Name+platform.VCenterVMSuffix) {
		// The name is not proof: prove ownership again on the path that deletes.
		if err := vm.RequireOwner(orphan.name, orphan.owner, env.Name); err != nil {
			return pruned, err
		}
		if err := vm.Destroy(ctx, orphan.ref); err != nil {
			return pruned, fmt.Errorf("vms: prune %q: %w", orphan.name, err)
		}
		pruned = append(pruned, orphan.name)
		logf.FromContext(ctx).Info("pruned a nested host the spec no longer names",
			"environment", env.Name, "vm", orphan.name)
	}
	return pruned, nil
}

// vmIsNotFound reports a finder not-found, which is the only lookup failure that
// means "the object is gone".
func vmIsNotFound(err error) bool {
	var notFound *find.NotFoundError
	var defNotFound *find.DefaultNotFoundError
	return errors.As(err, &notFound) || errors.As(err, &defNotFound)
}
