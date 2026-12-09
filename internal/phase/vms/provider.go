package vms

import (
	"context"
	"fmt"
	"path"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/vim25/mo"

	"github.com/jcpowermac/nested-provisioner/api/v1alpha1"
	"github.com/jcpowermac/nested-provisioner/internal/controller"
	"github.com/jcpowermac/nested-provisioner/internal/platform"
	"github.com/jcpowermac/nested-provisioner/internal/vsphere"
	"github.com/jcpowermac/nested-provisioner/internal/vsphere/ensure"
	"github.com/jcpowermac/nested-provisioner/internal/vsphere/vm"
)

// LeaseGVK is the vsphere-capacity-manager Lease. It is read as unstructured so
// this operator does not compile against another operator's API package, which
// would tie two release cadences together.
var LeaseGVK = schema.GroupVersionKind{
	Group: "vspherecapacitymanager.splat.io", Version: "v1", Kind: "Lease",
}

// defaultDiskGiB is the Ansible's DISKGB default for the nested data disk.
const defaultDiskGiB = 1024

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

// EnsureFolder creates the VM folder if it is missing.
func (p *VSphereProvisioner) EnsureFolder(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) error {
	c, err := p.connect(ctx, env)
	if err != nil {
		return err
	}
	datacenter := firstDatacenter(top)
	if datacenter == "" {
		return fmt.Errorf("vms: environment has no datacenter")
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
	c, err := p.connect(ctx, env)
	if err != nil {
		return Host{}, err
	}

	sizing, err := p.hostSizing(ctx, env, len(top.Hosts))
	if err != nil {
		return Host{}, err
	}

	cluster := clusterForHost(top, host)
	datacenter := firstDatacenter(top)

	spec := vm.CloneSpec{
		Name:           host,
		TemplatePath:   TemplateName(env.Spec.Media.ESXi.OVFURL),
		Datacenter:     datacenter,
		Cluster:        cluster,
		Folder:         p.Folder,
		CPUs:           sizing.CPUs,
		CoresPerSocket: sizing.CPUs,
		MemoryMiB:      sizing.MemoryMiB,
		NestedHV:       true,
		Networks:       top.Networks,
		DiskUnit:       2,
		DiskBytes:      sizing.DiskGiB * 1024 * 1024 * 1024,
	}

	cloned, created, err := vm.CloneFromTemplate(ctx, c.Finder(), spec)
	if err != nil {
		return Host{}, err
	}
	_ = created

	// Unit 2 does not exist on the template, so the clone cannot size it; grow it
	// here and treat a missing unit as already-correct.
	if disks, err := vm.Disks(ctx, cloned); err == nil {
		for _, d := range disks {
			if d.UnitNumber == 2 && d.CapacityBytes < spec.DiskBytes {
				if err := vm.ResizeDisk(ctx, cloned, 2, spec.DiskBytes); err != nil {
					return Host{}, err
				}
			}
		}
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

	address, err := guestAddress(ctx, cloned)
	if err == nil {
		result.Address = address
	}
	return result, nil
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
		return nil // gone is the goal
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
	lease, err := p.lease(ctx, env)
	if err != nil {
		return 0, 0, err
	}
	vcpus, _, _ := unstructured.NestedInt64(lease.Object, "spec", "vcpus")
	memory, _, _ := unstructured.NestedInt64(lease.Object, "spec", "memory")
	return int(vcpus), int(memory), nil
}

func (p *VSphereProvisioner) lease(ctx context.Context, env *v1alpha1.NestedEnvironment) (*unstructured.Unstructured, error) {
	if p.Client == nil {
		return nil, fmt.Errorf("vms: no client configured")
	}
	ns := env.Spec.Lease.Namespace
	if ns == "" {
		ns = env.Namespace
	}
	lease := &unstructured.Unstructured{}
	lease.SetGroupVersionKind(LeaseGVK)
	if err := p.Client.Get(ctx, types.NamespacedName{Name: env.Spec.Lease.Name, Namespace: ns}, lease); err != nil {
		return nil, fmt.Errorf("vms: get lease %s/%s: %w", ns, env.Spec.Lease.Name, err)
	}
	return lease, nil
}

// endpoint resolves the hosting vCenter from the Lease: status.server, falling
// back to the first pool for multi-pool leases.
func (p *VSphereProvisioner) endpoint(ctx context.Context, env *v1alpha1.NestedEnvironment) (string, error) {
	lease, err := p.lease(ctx, env)
	if err != nil {
		return "", err
	}
	server, _, _ := unstructured.NestedString(lease.Object, "status", "server")
	if server == "" {
		pools, _, _ := unstructured.NestedSlice(lease.Object, "status", "poolInfo")
		if len(pools) > 0 {
			if m, ok := pools[0].(map[string]any); ok {
				server, _, _ = unstructured.NestedString(m, "server")
			}
		}
	}
	if server == "" {
		return "", fmt.Errorf("vms: lease %q has no server", env.Spec.Lease.Name)
	}
	return server, nil
}

// credentials reads the Secret the spec names: keys username and password, the
// cloud-provider-vSphere contract.
func (p *VSphereProvisioner) credentials(ctx context.Context, env *v1alpha1.NestedEnvironment) (string, string, error) {
	if p.Client == nil {
		return "", "", fmt.Errorf("vms: no client configured")
	}
	var secret corev1.Secret
	if err := p.Client.Get(ctx, types.NamespacedName{Name: env.Spec.CredentialsSecret.Name, Namespace: env.Namespace}, &secret); err != nil {
		return "", "", fmt.Errorf("vms: get secret %q: %w", env.Spec.CredentialsSecret.Name, err)
	}
	user := string(secret.Data["username"])
	password := string(secret.Data["password"])
	if user == "" || password == "" {
		return "", "", fmt.Errorf("vms: secret %q must set username and password", env.Spec.CredentialsSecret.Name)
	}
	return user, password, nil
}

// connect returns a cached client for this environment's vCenter.
func (p *VSphereProvisioner) connect(ctx context.Context, env *v1alpha1.NestedEnvironment) (*vsphere.Client, error) {
	if p.Cache == nil {
		return nil, fmt.Errorf("vms: no vCenter cache configured")
	}
	server, err := p.endpoint(ctx, env)
	if err != nil {
		return nil, err
	}
	user, password, err := p.credentials(ctx, env)
	if err != nil {
		return nil, err
	}
	return p.Cache.Get(ctx, vsphere.Config{URL: server, Username: user, Password: password, Insecure: true})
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

// guestAddress returns the VM's IPv4 address, or an error when it has none yet.
func guestAddress(ctx context.Context, vmObj *object.VirtualMachine) (string, error) {
	var props mo.VirtualMachine
	if err := vmObj.Properties(ctx, vmObj.Reference(), []string{"guest.ipAddress"}, &props); err != nil {
		return "", err
	}
	if props.Guest == nil || props.Guest.IpAddress == "" {
		return "", fmt.Errorf("vm: %q has no guest address yet", vmObj.Name())
	}
	return props.Guest.IpAddress, nil
}

// TemplateName is the inventory name of the template the OVF was imported as: the
// OVF's base name without its extension. The import itself is M2 work; M1
// requires the template to exist, which is what the Ansible's content-library
// sync produced.
func TemplateName(ovfURL string) string {
	base := path.Base(strings.TrimSuffix(ovfURL, "/"))
	base = strings.TrimSuffix(base, ".ova")
	base = strings.TrimSuffix(base, ".ovf")
	return base
}
