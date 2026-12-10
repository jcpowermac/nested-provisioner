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
	"strings"

	"sigs.k8s.io/controller-runtime/pkg/client"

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

// LeaseGVK is re-exported for tests and callers.
var LeaseGVK = vsphere.LeaseGVK

// defaultDiskGiB is the Ansible's DISKGB default for the nested data disk.
const defaultDiskGiB = 1024

// ErrLeasePending means the Lease exists but has not been fulfilled yet. It is
// transient: the phase requeues instead of failing the job.
var ErrLeasePending = vsphere.ErrLeasePending

// VSphereProvisioner is the real Provisioner: it resolves the lease and the
// credential Secret, then drives ensure/ and vm/ over a cached connection.
type VSphereProvisioner struct {
	// Client reads the Lease and the Secret.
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
// Placement comes from the **lease** (target), not from the spec: the spec's
// datacenter and cluster are the ones this operator creates *inside* the nested
// vCenter, which does not exist when the hosts are cloned. Using the spec's names
// here would ask the hosting vCenter for a datacenter that is not there yet.
func CloneSpecFor(env *v1alpha1.NestedEnvironment, top *platform.Topology, target vsphere.Target, host string, sizing Sizing, folder string) (vm.CloneSpec, error) {
	if target.Datacenter == "" {
		return vm.CloneSpec{}, fmt.Errorf("vms: lease names no datacenter to place host %q in", host)
	}
	if target.Cluster == "" {
		return vm.CloneSpec{}, fmt.Errorf("vms: lease names no cluster to place host %q in", host)
	}
	networks := target.Networks
	if len(networks) == 0 {
		networks = top.Networks
	}
	return vm.CloneSpec{
		Name:           host,
		TemplatePath:   TemplateName(env.Spec.Media.ESXi.OVFURL, target.Cluster),
		Datacenter:     target.Datacenter,
		Cluster:        target.Cluster,
		Datastore:      target.Datastore,
		Owner:          env.Name,
		Folder:         folder,
		CPUs:           sizing.CPUs,
		CoresPerSocket: sizing.CPUs,
		MemoryMiB:      sizing.MemoryMiB,
		NestedHV:       true,
		Networks:       networks,
		DiskUnit:       2,
		DiskBytes:      sizing.DiskGiB * 1024 * 1024 * 1024,
	}, nil
}

// EnsureFolder creates the VM folder if it is missing, under the leased datacenter.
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
		return fmt.Errorf("vms: the lease names no datacenter")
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

	sizing, err := p.hostSizing(ctx, env, len(top.Hosts))
	if err != nil {
		return Host{}, err
	}
	target, err := p.target(ctx, env)
	if err != nil {
		return Host{}, err
	}

	spec, err := CloneSpecFor(env, top, target, host, sizing, p.Folder)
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
		Name:       spec.Name,
		OVFURL:     env.Spec.Media.ESXi.OVFURL,
		Datacenter: spec.Datacenter,
		Cluster:    spec.Cluster,
		Folder:     spec.Folder,
		Datastore:  spec.Datastore,
		Networks:   spec.Networks,
		Owner:      spec.Owner,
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
	existing, err := c.Finder().VirtualMachine(ctx, name)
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
	if owner != "" && owner != env.Name {
		return fmt.Errorf("vms: refusing to delete %q: owned by %q, not %q", name, owner, env.Name)
	}
	task, err := existing.Destroy(ctx)
	if err != nil {
		return fmt.Errorf("vms: destroy %q: %w", name, err)
	}
	return task.Wait(ctx)
}

// Sizing is the per-host hardware, derived from the lease the way the Ansible
// divided it (main.yml:110-113).
type Sizing struct {
	CPUs      int32
	MemoryMiB int64
	DiskGiB   int64
}

func (p *VSphereProvisioner) hostSizing(ctx context.Context, env *v1alpha1.NestedEnvironment, hosts int) (Sizing, error) {
	if hosts < 1 {
		hosts = 1
	}
	vcpus, memoryGiB, err := p.leaseCapacity(ctx, env)
	if err != nil {
		return Sizing{}, err
	}
	sizing := Sizing{DiskGiB: defaultDiskGiB}
	if vcpus > 0 {
		sizing.CPUs = int32(vcpus / hosts)
	}
	if sizing.CPUs < 1 {
		sizing.CPUs = 1
	}
	if memoryGiB > 0 {
		sizing.MemoryMiB = int64(memoryGiB) * 1024 / int64(hosts)
	}
	return sizing, nil
}

// leaseCapacity reads spec.vcpus and spec.memory (GiB) from the Lease.
func (p *VSphereProvisioner) leaseCapacity(ctx context.Context, env *v1alpha1.NestedEnvironment) (int, int, error) {
	target, err := p.target(ctx, env)
	if err != nil {
		return 0, 0, err
	}
	return target.VCPUs, target.MemoryGiB, nil
}

// target resolves the lease and Secret once, for every call that needs them.
func (p *VSphereProvisioner) target(ctx context.Context, env *v1alpha1.NestedEnvironment) (vsphere.Target, error) {
	leaseNS := env.Spec.Lease.Namespace
	if leaseNS == "" {
		leaseNS = env.Namespace
	}
	return vsphere.Resolve(ctx, p.Client, env.Spec.Lease.Name, leaseNS,
		env.Spec.CredentialsSecret.Name, env.Namespace)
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

func firstDatacenter(top *platform.Topology) string {
	if top == nil || len(top.Datacenters) == 0 {
		return ""
	}
	return top.Datacenters[0]
}

// clusterForHost finds the cluster of the failure domain that owns this host.
func clusterForHost(top *platform.Topology, host string) string {
	if top == nil {
		return ""
	}
	for i, fd := range top.FailureDomains {
		for _, h := range top.HostsByFailureDomain()[fd] {
			if h == host && i < len(top.Clusters) {
				return top.Clusters[i]
			}
		}
	}
	if len(top.Clusters) > 0 {
		return top.Clusters[0]
	}
	return ""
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

// vmIsNotFound reports a finder not-found, which is the only lookup failure that
// means "the object is gone".
func vmIsNotFound(err error) bool {
	var notFound *find.NotFoundError
	var defNotFound *find.DefaultNotFoundError
	return errors.As(err, &notFound) || errors.As(err, &defNotFound)
}
