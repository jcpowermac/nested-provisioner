// Package platform turns a NestedEnvironment spec into the concrete set of
// vSphere objects the reconciler has to converge. It does no I/O: everything
// here is derivable from the spec, which is what replaces a state file.
package platform

import (
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/jcpowermac/nested-provisioner/api/v1alpha1"
)

// Names are derived, never recorded (design §5.3).
const (
	// DatacenterPrefix produces cidatacenter-nested-<n>, matching the Ansible.
	DatacenterPrefix = "cidatacenter-nested-"
	// ClusterPrefix produces cicluster-nested-<n>, matching the Ansible.
	ClusterPrefix = "cicluster-nested-"
	// ResourcePoolName is created inside every nested cluster.
	ResourcePoolName = "ipi-ci-clusters"
	// FolderName holds the nested VMs.
	FolderName = "nested"
	// VCenterVMSuffix names the nested vCenter VM: <environment>-vcenter.
	VCenterVMSuffix = "-vcenter"
)

// Topology is the derived shape of one nested environment.
type Topology struct {
	// Environment is the NestedEnvironment's name, used as the object prefix.
	Environment string
	// Datacenters are the nested datacenter names, one per failure domain.
	Datacenters []string
	// Clusters are the nested cluster names, one per failure domain, index
	// aligned with Datacenters.
	Clusters []string
	// Hosts are the nested ESXi VM names, numbered cumulatively from 1 across
	// all failure domains (the Ansible's <CLUSTER_NAME>-<i>).
	Hosts []string
	// VCenterVM is the nested vCenter VM name.
	VCenterVM string
	// Networks are the distinct portgroups across all failure domains, in the
	// order they first appear.
	Networks []string
	// HostsPerFailureDomain is the effective (defaulted) host count.
	HostsPerFailureDomain int
	// FailureDomains is the spec order, kept so callers never rely on map order.
	FailureDomains []string

	hostsByFD map[string][]string
}

// HostsByFailureDomain returns the hosts of each failure domain.
func (t *Topology) HostsByFailureDomain() map[string][]string {
	out := make(map[string][]string, len(t.hostsByFD))
	for k, v := range t.hostsByFD {
		out[k] = append([]string(nil), v...)
	}
	return out
}

// HostIndex returns the 1-based index of host in the cumulative host list.
func (t *Topology) HostIndex(host string) int {
	for i, h := range t.Hosts {
		if h == host {
			return i + 1
		}
	}
	return 0
}

// Derive validates the spec and computes the object names.
func Derive(env *v1alpha1.NestedEnvironment) (*Topology, error) {
	if err := Validate(env); err != nil {
		return nil, err
	}

	perFD := 1
	if env.Spec.HostsPerFailureDomain != nil {
		perFD = int(*env.Spec.HostsPerFailureDomain)
	}

	top := &Topology{
		Environment:           env.Name,
		VCenterVM:             env.Name + VCenterVMSuffix,
		HostsPerFailureDomain: perFD,
		hostsByFD:             make(map[string][]string, len(env.Spec.FailureDomains)),
	}

	seenNetwork := make(map[string]bool)
	index := 0
	for i, fd := range env.Spec.FailureDomains {
		top.FailureDomains = append(top.FailureDomains, fd.Name)
		top.Datacenters = append(top.Datacenters, DatacenterPrefix+strconv.Itoa(i))
		top.Clusters = append(top.Clusters, ClusterPrefix+strconv.Itoa(i))
		for j := 0; j < perFD; j++ {
			index++
			host := fmt.Sprintf("%s-%d", env.Name, index)
			top.Hosts = append(top.Hosts, host)
			top.hostsByFD[fd.Name] = append(top.hostsByFD[fd.Name], host)
		}
		for _, n := range fd.Networks {
			if !seenNetwork[n] {
				seenNetwork[n] = true
				top.Networks = append(top.Networks, n)
			}
		}
	}
	return top, nil
}

// Validate checks everything a CRD schema cannot express, and returns the first
// problem with a message that names the field. The Kubernetes API validates
// requiredness, bounds and enums; this validates meaning.
func Validate(env *v1alpha1.NestedEnvironment) error {
	spec := env.Spec

	if strings.TrimSpace(env.Name) == "" {
		return fmt.Errorf("metadata.name is required")
	}
	if strings.TrimSpace(spec.Lease.Name) == "" {
		return fmt.Errorf("lease.name is required")
	}
	if strings.TrimSpace(spec.CredentialsSecret.Name) == "" {
		return fmt.Errorf("credentialsSecret.name is required")
	}

	if err := validateOVF("media.esxi.ovfURL", spec.Media.ESXi.OVFURL); err != nil {
		return err
	}
	if err := validateOVF("media.vcenter.ovfURL", spec.Media.VCenter.OVFURL); err != nil {
		return err
	}
	// An ESXi newer than its vCenter is not a supported pair. Unknown or empty
	// versions are advisory and pass: a new vSphere build must not need a code
	// change here.
	if e, v := versionMajor(spec.Media.ESXi.Version), versionMajor(spec.Media.VCenter.Version); e > 0 && v > 0 && e > v {
		return fmt.Errorf("media.esxi.version %q is newer than media.vcenter.version %q",
			spec.Media.ESXi.Version, spec.Media.VCenter.Version)
	}

	if spec.HostsPerFailureDomain != nil && *spec.HostsPerFailureDomain < 1 {
		return fmt.Errorf("hostsPerFailureDomain must be at least 1, got %d", *spec.HostsPerFailureDomain)
	}
	if spec.TimeoutSeconds != nil && *spec.TimeoutSeconds < 60 {
		return fmt.Errorf("timeoutSeconds must be at least 60, got %d", *spec.TimeoutSeconds)
	}
	switch spec.DatastoreSharing {
	case "", "Shared", "Dedicated":
	default:
		return fmt.Errorf("datastoreSharing must be Shared or Dedicated, got %q", spec.DatastoreSharing)
	}

	if len(spec.FailureDomains) == 0 {
		return fmt.Errorf("failureDomains must list at least one failure domain")
	}
	seen := make(map[string]bool, len(spec.FailureDomains))
	for i, fd := range spec.FailureDomains {
		if strings.TrimSpace(fd.Name) == "" {
			return fmt.Errorf("failureDomains[%d].name is required", i)
		}
		if seen[fd.Name] {
			return fmt.Errorf("failureDomains[%d].name %q is a duplicate", i, fd.Name)
		}
		seen[fd.Name] = true
		if len(fd.Networks) == 0 {
			return fmt.Errorf("failureDomains[%d].networks must list at least one portgroup", i)
		}
		for j, n := range fd.Networks {
			if strings.TrimSpace(n) == "" {
				return fmt.Errorf("failureDomains[%d].networks[%d] is empty", i, j)
			}
		}
	}
	return nil
}

func validateOVF(field, raw string) error {
	if strings.TrimSpace(raw) == "" {
		return fmt.Errorf("%s is required", field)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%s is not a URL: %v", field, err)
	}
	switch u.Scheme {
	case "http", "https":
		if u.Host == "" {
			return fmt.Errorf("%s has no host: %q", field, raw)
		}
	default:
		return fmt.Errorf("%s must be http(s), got scheme %q", field, u.Scheme)
	}
	return nil
}

// versionMajor extracts the leading integer of a vSphere version string
// ("8.0u2c" -> 8). An unparseable or empty version returns 0, meaning "unknown".
func versionMajor(v string) int {
	if v == "" {
		return 0
	}
	end := 0
	for end < len(v) && v[end] >= '0' && v[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0
	}
	n, err := strconv.Atoi(v[:end])
	if err != nil {
		return 0
	}
	return n
}

// SortedHostsByFailureDomain is a deterministic rendering, for logs and tests.
func (t *Topology) SortedHostsByFailureDomain() [][2]string {
	out := make([][2]string, 0, len(t.Hosts))
	for _, fd := range t.FailureDomains {
		for _, h := range t.hostsByFD[fd] {
			out = append(out, [2]string{fd, h})
		}
	}
	return out
}

// Names returns every derived object name, sorted, for diffing against vSphere.
func (t *Topology) Names() []string {
	var all []string
	all = append(all, t.Datacenters...)
	all = append(all, t.Clusters...)
	all = append(all, t.Hosts...)
	all = append(all, t.VCenterVM)
	all = append(all, ResourcePoolName)
	sort.Strings(all)
	return all
}
