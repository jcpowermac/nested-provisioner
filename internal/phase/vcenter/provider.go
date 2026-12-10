package vcenter

import (
	"context"
	"fmt"
	"net"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/jcpowermac/nested-provisioner/api/v1alpha1"
	"github.com/jcpowermac/nested-provisioner/internal/controller"
	"github.com/jcpowermac/nested-provisioner/internal/platform"
	"github.com/jcpowermac/nested-provisioner/internal/vsphere"
	"github.com/jcpowermac/nested-provisioner/internal/vsphere/vm"
)

// defaultDeploymentOption is the Ansible's t-shirt size for the appliance
// (vcnested.yml:74 sets DeploymentOption.value: tiny).
const defaultDeploymentOption = "tiny"

// probeTimeout bounds one API probe.
const probeTimeout = 10 * time.Second

// VSphereProvisioner deploys the nested vCenter from its OVF and reports when
// its API answers.
type VSphereProvisioner struct {
	// Client reads the Lease and the credential Secret.
	Client client.Client
	// Cache holds the connection to the hosting vCenter.
	Cache *vsphere.Cache
	// Folder is the VM folder under the datacenter.
	Folder string
	// CACertFetcher is injectable for tests; nil uses vsphere.CACert.
	CACertFetcher func(ctx context.Context, address string, timeout time.Duration) (string, error)
	// Dialer is injectable for tests; nil dials tcp/443.
	Dialer func(ctx context.Context, address string, timeout time.Duration) error
}

// NewVSphereProvisioner returns the real provisioner.
func NewVSphereProvisioner(c client.Client, cache *vsphere.Cache) *VSphereProvisioner {
	return &VSphereProvisioner{Client: c, Cache: cache, Folder: "vm/" + platform.FolderName}
}

// EnsureVCenter deploys the appliance and reports its state. It never blocks: a
// booting appliance is reported as not ready and the phase requeues.
func (p *VSphereProvisioner) EnsureVCenter(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) (Appliance, error) {
	target, err := p.target(ctx, env)
	if err != nil {
		return Appliance{}, err
	}
	c, err := p.Cache.Get(ctx, target.Config)
	if err != nil {
		return Appliance{}, err
	}

	name := env.Name + platform.VCenterVMSuffix
	spec := vm.OVFSpec{
		Name:             name,
		OVFURL:           env.Spec.Media.VCenter.OVFURL,
		Datacenter:       firstDatacenter(top),
		Cluster:          firstCluster(top),
		Folder:           p.Folder,
		Datastore:        target.Datastore,
		DeploymentOption: deploymentOption(env),
		Properties:       VAppProperties(env, target.Config.Password),
		Networks:         deploymentNetwork(top),
		Owner:            env.Name,
	}

	deployed, _, err := vm.DeployFromOvf(ctx, c.Client, c.Finder(), spec)
	if err != nil {
		return Appliance{}, err
	}

	state, err := vm.State(ctx, deployed)
	if err != nil {
		return Appliance{}, err
	}
	if state != "poweredOn" {
		if err := vm.PowerOn(ctx, deployed); err != nil {
			return Appliance{}, err
		}
		return Appliance{Name: name, PoweredOn: false}, nil
	}

	appliance := Appliance{Name: name, PoweredOn: true}

	address, err := vm.GuestAddress(ctx, deployed)
	if err != nil {
		// No address yet is normal for several minutes after power on.
		return appliance, nil
	}
	appliance.Address = address

	if err := p.probe(ctx, address); err != nil {
		return appliance, nil
	}
	ca, err := p.certificate(ctx, address)
	if err != nil {
		return appliance, nil
	}
	appliance.CACert = ca
	appliance.Ready = true
	return appliance, nil
}

// DeleteVCenter removes the appliance, and treats a missing one as success
// because teardown is retried.
func (p *VSphereProvisioner) DeleteVCenter(ctx context.Context, env *v1alpha1.NestedEnvironment, _ *controller.DeleteScope) error {
	target, err := p.target(ctx, env)
	if err != nil {
		return err
	}
	c, err := p.Cache.Get(ctx, target.Config)
	if err != nil {
		return err
	}
	name := env.Name + platform.VCenterVMSuffix
	existing, err := c.Finder().VirtualMachine(ctx, name)
	if err != nil {
		if strings.Contains(err.Error(), "not found") {
			return nil
		}
		return fmt.Errorf("vcenter: look up %q: %w", name, err)
	}
	owner, err := vm.OwnerOf(ctx, existing)
	if err != nil {
		return err
	}
	if owner != "" && owner != env.Name {
		return fmt.Errorf("vcenter: refusing to delete %q: owned by %q", name, owner)
	}
	task, err := existing.Destroy(ctx)
	if err != nil {
		return fmt.Errorf("vcenter: destroy %q: %w", name, err)
	}
	return task.Wait(ctx)
}

// VAppProperties is the appliance's OVF property set, from vcnested.yml:61-100.
// The passwords are the vCenter credential the Secret already holds, which is
// what the Ansible did too (NESTED_PASSWORD is the vCenter password).
func VAppProperties(env *v1alpha1.NestedEnvironment, password string) map[string]string {
	domain := env.Spec.VCenter.Domain
	if domain == "" {
		domain = "vsphere.local"
	}
	return map[string]string{
		"guestinfo.cis.appliance.net.addr.family": "ipv4",
		"guestinfo.cis.appliance.net.mode":        "dhcp",
		"guestinfo.cis.appliance.root.passwd":     password,
		"guestinfo.cis.vmdir.password":            password,
		"guestinfo.cis.deployment.autoconfig":     "True",
		"guestinfo.cis.appliance.root.shell":      "True",
		"guestinfo.cis.appliance.ssh.enabled":     "True",
		"domain":                                  domain,
	}
}

func deploymentOption(env *v1alpha1.NestedEnvironment) string {
	if env.Spec.VCenter.DeploymentOption != "" {
		return env.Spec.VCenter.DeploymentOption
	}
	return defaultDeploymentOption
}

func (p *VSphereProvisioner) target(ctx context.Context, env *v1alpha1.NestedEnvironment) (vsphere.Target, error) {
	if p.Client == nil {
		return vsphere.Target{}, fmt.Errorf("vcenter: no client configured")
	}
	if p.Cache == nil {
		return vsphere.Target{}, fmt.Errorf("vcenter: no vCenter cache configured")
	}
	leaseNS := env.Spec.Lease.Namespace
	if leaseNS == "" {
		leaseNS = env.Namespace
	}
	return vsphere.Resolve(ctx, p.Client, env.Spec.Lease.Name, leaseNS,
		env.Spec.CredentialsSecret.Name, env.Namespace)
}

// probe checks that the appliance answers on 443. The API is not usable until
// then, and the installer would fail 20 minutes later without this.
func (p *VSphereProvisioner) probe(ctx context.Context, address string) error {
	if p.Dialer != nil {
		return p.Dialer(ctx, address, probeTimeout)
	}
	dialer := &net.Dialer{Timeout: probeTimeout}
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(address, "443"))
	if err != nil {
		return err
	}
	return conn.Close()
}

func (p *VSphereProvisioner) certificate(ctx context.Context, address string) (string, error) {
	if p.CACertFetcher != nil {
		return p.CACertFetcher(ctx, address, vsphere.CACertTimeout)
	}
	return vsphere.CACert(ctx, address, vsphere.CACertTimeout)
}

func firstDatacenter(top *platform.Topology) string {
	if top == nil || len(top.Datacenters) == 0 {
		return ""
	}
	return top.Datacenters[0]
}

func firstCluster(top *platform.Topology) string {
	if top == nil || len(top.Clusters) == 0 {
		return ""
	}
	return top.Clusters[0]
}

// deploymentNetwork is the first portgroup: both ESXi adapters and the appliance
// attach to the lease's deployment network (esxinested.yml:69-74).
func deploymentNetwork(top *platform.Topology) []string {
	if top == nil || len(top.Networks) == 0 {
		return nil
	}
	return top.Networks[:1]
}

var _ Provisioner = (*VSphereProvisioner)(nil)

// keep corev1 imported for the Secret type used through vsphere.Resolve.
var _ corev1.Secret
