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
const apiProbeTimeout = 60 * time.Second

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
	// Prober is injectable for tests; nil uses an authenticated API call.
	Prober func(ctx context.Context, address string, cfg vsphere.Config) error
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
	spec := OVFSpecFor(env, top, target, name, p.Folder)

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

	// An open 443 is not a working API: the VCSA appliance answers the socket
	// several minutes before vmdir/SSO is up, and the step's installer would fail
	// later. Ask the API, with credentials, for the same reason the Ansible does
	// (vcnested.yml:132-141).
	if err := p.probeAPI(ctx, address, target.Config); err != nil {
		return appliance, nil
	}
	// The certificate is fetched only once the appliance is configured: it
	// regenerates its self-signed certificate during first boot, so an earlier
	// read is the wrong certificate.
	ca, err := p.certificate(ctx, address)
	if err != nil {
		return appliance, nil
	}
	appliance.CACert = ca
	appliance.Ready = true
	return appliance, nil
}

// OVFSpecFor builds the appliance deploy.
//
// Like the host clone, the appliance is deployed into the *leased* datacenter and
// cluster (target), because the nested ones do not exist until this appliance
// creates them. The networks are the lease's portgroups for the same reason.
func OVFSpecFor(env *v1alpha1.NestedEnvironment, top *platform.Topology, target vsphere.Target, name, folder string) vm.OVFSpec {
	networks := target.Networks
	if len(networks) == 0 {
		networks = deploymentNetwork(top)
	}
	return vm.OVFSpec{
		Name:             name,
		OVFURL:           env.Spec.Media.VCenter.OVFURL,
		Datacenter:       target.Datacenter,
		Cluster:          target.Cluster,
		Folder:           folder,
		Datastore:        target.Datastore,
		DeploymentOption: deploymentOption(env),
		Properties:       VAppProperties(env, target.Config.Password),
		Networks:         networks,
		Owner:            env.Name,
	}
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

// probeAPI makes an authenticated call to the appliance. A TCP dial is not
// enough: the appliance opens 443 minutes before its API works, and treating
// that as Ready would publish a vCenter the installer cannot use.
func (p *VSphereProvisioner) probeAPI(ctx context.Context, address string, cfg vsphere.Config) error {
	if p.Prober != nil {
		return p.Prober(ctx, address, cfg)
	}
	probeCtx, cancel := context.WithTimeout(ctx, apiProbeTimeout)
	defer cancel()

	target := cfg
	target.URL = "https://" + net.JoinHostPort(address, "443") + "/sdk"

	client, err := vsphere.New(probeCtx, target)
	if err != nil {
		return err
	}
	defer client.Logout(context.Background())

	// An authenticated session proves SSO is up and the credentials work, which
	// is what the Ansible's vmware_about_info proved.
	return client.Authenticated(probeCtx)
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
