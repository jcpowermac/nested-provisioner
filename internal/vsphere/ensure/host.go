package ensure

import (
	"context"
	"fmt"
	"strings"

	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/vim25/soap"
	vimtypes "github.com/vmware/govmomi/vim25/types"
)

// HostSpec is one nested ESXi host to add to the nested inventory.
type HostSpec struct {
	// Datacenter and Cluster place the host. An empty Cluster means a standalone
	// host, which is what a host-group failure domain with one host becomes.
	Datacenter string
	Cluster    string
	// Address is the nested ESXi host's management address: the ESXi VM's guest
	// IP. The Ansible added hosts by IP (addhosts_vcenter.yml:98-113).
	Address string
	// Username and Password are the nested ESXi credentials; the Ansible used
	// administrator@vsphere.local against the nested vCenter, and root against
	// the host itself.
	Username string
	Password string
	// Name is the inventory name when the host is added standalone. Empty uses
	// the address, which is what vCenter does.
	Name string
}

// EnsureHost adds a nested ESXi host to a cluster, or as a standalone host when
// no cluster is given.
//
// This operation mutates the leased infrastructure, so it validates its inputs
// before touching anything: an empty address would be interpreted by vSphere as
// "add the local host", which is never what CI wants.
func EnsureHost(ctx context.Context, rt soap.RoundTripper, f *find.Finder, spec HostSpec) (bool, error) {
	if strings.TrimSpace(spec.Address) == "" {
		return false, fmt.Errorf("ensure: host address is required")
	}
	if strings.TrimSpace(spec.Datacenter) == "" {
		return false, fmt.Errorf("ensure: datacenter is required for host %q", spec.Address)
	}
	if strings.TrimSpace(spec.Username) == "" || spec.Password == "" {
		return false, fmt.Errorf("ensure: credentials are required for host %q", spec.Address)
	}

	name := spec.Name
	if name == "" {
		name = spec.Address
	}

	dc, err := DatacenterByName(ctx, f, spec.Datacenter)
	if err != nil {
		return false, fmt.Errorf("ensure: datacenter %q: %w", spec.Datacenter, err)
	}

	// Already a host? Then there is nothing to add, whoever added it.
	// Already a host? Then there is nothing to add, whichever cluster it is in:
	// re-running a reconcile must be a no-op rather than a second host entry.
	if existing, err := f.HostSystem(ctx, spec.Address); err == nil {
		_ = existing
		return false, nil
	} else if !isNotFound(err) {
		return false, fmt.Errorf("ensure: look up host %q: %w", spec.Address, err)
	}

	connection := vimtypes.HostConnectSpec{
		HostName: spec.Address,
		UserName: spec.Username,
		Password: spec.Password,
		Force:    true,
	}

	if spec.Cluster != "" {
		cluster, err := f.ClusterComputeResource(ctx, spec.Cluster)
		if err != nil {
			return false, fmt.Errorf("ensure: cluster %q: %w", spec.Cluster, err)
		}
		task, err := cluster.AddHost(ctx, connection, true, nil, nil)
		if err != nil {
			if isAlreadyExists(err) {
				return false, nil
			}
			return false, fmt.Errorf("ensure: add host %q to %q: %w", spec.Address, spec.Cluster, err)
		}
		if err := task.Wait(ctx); err != nil {
			return false, fmt.Errorf("ensure: wait for host %q: %w", spec.Address, err)
		}
		return true, nil
	}

	folders, err := dc.Folders(ctx)
	if err != nil {
		return false, fmt.Errorf("ensure: folders of %q: %w", spec.Datacenter, err)
	}
	task, err := folders.HostFolder.AddStandaloneHost(ctx, connection, true, nil, nil)
	if err != nil {
		if isAlreadyExists(err) {
			return false, nil
		}
		return false, fmt.Errorf("ensure: add standalone host %q: %w", spec.Address, err)
	}
	if err := task.Wait(ctx); err != nil {
		return false, fmt.Errorf("ensure: wait for standalone host %q: %w", spec.Address, err)
	}
	return true, nil
}

// HostSystemOf resolves a host by address, for callers that need its datastore
// system or its network devices.
func HostSystemOf(ctx context.Context, f *find.Finder, address string) (*object.HostSystem, error) {
	host, err := f.HostSystem(ctx, address)
	if err != nil {
		return nil, fmt.Errorf("ensure: host %q: %w", address, err)
	}
	return host, nil
}
