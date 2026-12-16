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
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/jcpowermac/nested-provisioner/api/v1alpha1"
	"github.com/jcpowermac/nested-provisioner/internal/controller"
	"github.com/jcpowermac/nested-provisioner/internal/platform"
	"github.com/jcpowermac/nested-provisioner/internal/vsphere"
	certs "github.com/jcpowermac/nested-provisioner/internal/vsphere/vcenter"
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
	// Client reads the credential Secret.
	Client client.Client
	// Cache holds the connection to the hosting vCenter.
	Cache *vsphere.Cache
	// Folder is the VM folder under the datacenter.
	Folder string
	// CACertFetcher is injectable for tests; nil downloads the appliance's
	// /certs/download.zip.
	CACertFetcher func(ctx context.Context, baseURL string) (string, error)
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

	finder, err := c.FinderAt(ctx, target.Datacenter)
	if err != nil {
		return Appliance{}, err
	}
	deployed, _, err := vm.DeployFromOvf(ctx, c.Client, finder, spec)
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

	// observeAPI is the readiness test, and it probes: an open 443 is not a
	// working API, so asking once, with credentials, is the whole check
	// (vcnested.yml:132-141).
	return p.observeAPI(ctx, appliance, nestedConfig(target.Config, env)), nil
}

// observeAPI asks the appliance's API for an authenticated answer and then reads
// its CA bundle. In that order: the appliance regenerates its certificate during
// first boot, so a read before the API answers is the wrong certificate. Both a
// silent API and a failed read are "not ready yet", not faults.
func (p *VSphereProvisioner) observeAPI(ctx context.Context, appliance Appliance, cfg vsphere.Config) Appliance {
	if err := p.probeAPI(ctx, appliance.Address, cfg); err != nil {
		return appliance
	}
	ca, err := p.certificate(ctx, appliance.Address)
	if err != nil {
		return appliance
	}
	appliance.CACert = ca
	appliance.Ready = true
	return appliance
}

// OVFSpecFor builds the appliance deploy.
//
// Like the host clone, the appliance is deployed into the datacenter and cluster
// spec.deploymentTarget names (target), because the nested ones do not exist until
// this appliance creates them. The networks come from the target for the same
// reason: spec.deploymentTarget.networks is required, so there is no fallback to
// the nested inventory's portgroup names (the first deployment's mistake).
func OVFSpecFor(env *v1alpha1.NestedEnvironment, top *platform.Topology, target vsphere.Target, name, folder string) vm.OVFSpec {
	return vm.OVFSpec{
		Name:             name,
		OVFURL:           env.Spec.Media.VCenter.OVFURL,
		Datacenter:       target.Datacenter,
		Cluster:          target.Cluster,
		Folder:           folder,
		Datastore:        target.Datastore,
		DeploymentOption: deploymentOption(env),
		Properties:       VAppProperties(env, target.Config.Password),
		Networks:         target.Networks,
		Owner:            env.Name,
		Lease:            env.Spec.Lease.Name,
		JobNamespace:     env.Labels[controller.JobNamespaceLabel],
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
	// Same reason as the host delete: the shared finder needs a datacenter before
	// it can resolve a name.
	finder, err := c.FinderAt(ctx, target.Datacenter)
	if err != nil {
		return err
	}
	existing, err := finder.VirtualMachine(ctx, name)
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
	if err := vm.RequireOwner(name, owner, env.Name); err != nil {
		return fmt.Errorf("vcenter: %w", err)
	}
	if err := vm.Destroy(ctx, existing); err != nil {
		return fmt.Errorf("vcenter: %w", err)
	}
	return nil
}

// VAppProperties is the appliance's OVF property set, from vcnested.yml:61-100.
// The passwords are the vCenter credential the Secret already holds, which is
// what the Ansible did too (NESTED_PASSWORD is the vCenter password).
func VAppProperties(env *v1alpha1.NestedEnvironment, password string) map[string]string {
	domain := nestedDomain(env)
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

// nestedDomain is the SSO domain the appliance is configured with.
func nestedDomain(env *v1alpha1.NestedEnvironment) string {
	if env.Spec.VCenter.Domain == "" {
		return "vsphere.local"
	}
	return env.Spec.VCenter.Domain
}

// nestedConfig is the connection to the appliance itself. The password is the
// hosting vCenter's, but the account is not: the appliance's SSO admin is
// administrator@<domain>, and the Secret's username is the hosting vCenter's
// (VAppProperties is what gives the appliance that domain).
func nestedConfig(cfg vsphere.Config, env *v1alpha1.NestedEnvironment) vsphere.Config {
	cfg.Username = "administrator@" + nestedDomain(env)
	return cfg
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
	return vsphere.ResolveFor(ctx, p.Client, env)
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
	defer func() {
		logoutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		client.Logout(logoutCtx)
	}()

	// An authenticated session proves SSO is up and the credentials work, which
	// is what the Ansible's vmware_about_info proved.
	return client.Authenticated(probeCtx)
}

// certificate reads the trusted CA bundle the appliance serves. The client skips
// verification because the appliance's own certificate is not trusted yet: the
// bundle is the trust anchor, and it is what CI published as
// additional_ca_cert.pem before this.
func (p *VSphereProvisioner) certificate(ctx context.Context, address string) (string, error) {
	baseURL := "https://" + net.JoinHostPort(address, "443")
	if p.CACertFetcher != nil {
		return p.CACertFetcher(ctx, baseURL)
	}
	ctx, cancel := context.WithTimeout(ctx, vsphere.CACertTimeout)
	defer cancel()

	tr := &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // the bundle is what becomes trusted
	}
	defer tr.CloseIdleConnections()
	return certs.FetchCABundle(ctx, baseURL, &http.Client{Transport: tr})
}

var _ Provisioner = (*VSphereProvisioner)(nil)

// keep corev1 imported for the Secret type used through vsphere.Resolve.
var _ corev1.Secret
