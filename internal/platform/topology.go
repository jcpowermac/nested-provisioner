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

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/jcpowermac/nested-provisioner/api/v1alpha1"
)

// Names are derived, never recorded (design §5.3).
const (
	// ResourcePoolName is created inside every nested cluster.
	ResourcePoolName = "ipi-ci-clusters"
	// FolderName holds the nested VMs, under <datacenter>/vm.
	FolderName = "nested"
	// VCenterVMSuffix names the nested vCenter VM: <environment>-vcenter.
	VCenterVMSuffix = "-vcenter"
)

// Topology is the derived shape of one nested environment.
type Topology struct {
	// Environment is the NestedEnvironment's name, which the step sets to
	// CLUSTER_NAME and which owns everything created here.
	Environment string
	// Datacenters are the distinct nested datacenter names, in the order they
	// first appear in the spec. Several failure domains may share one.
	Datacenters []string
	// Clusters is one entry per failure domain, index aligned with
	// FailureDomains. Entries may repeat: the host-groups spec points both
	// failure domains at the same cluster.
	Clusters []string
	// Hosts are the nested ESXi VM names from spec.hosts, in spec order.
	Hosts []string
	// VCenterVM is the nested vCenter VM name.
	VCenterVM string
	// Networks are the distinct portgroups across all failure domains, in the
	// order they first appear.
	Networks []string
	// FailureDomains is the spec order, kept so callers never rely on map order.
	FailureDomains []string

	hostsByFD    map[string][]string
	datacenterBy map[string]string
	fdByHost     map[string]string
	sizingBy     map[string]v1alpha1.Sizing
}

// SizingFor returns the effective sizing of a host: its own override when set,
// otherwise the shared spec.sizing. An unknown host returns the zero Sizing.
func (t *Topology) SizingFor(host string) v1alpha1.Sizing {
	if t.sizingBy == nil {
		return v1alpha1.Sizing{}
	}
	return t.sizingBy[host]
}

// effectiveSizing applies a host's override over the shared sizing.
func effectiveSizing(shared v1alpha1.Sizing, override *v1alpha1.Sizing) v1alpha1.Sizing {
	if override != nil {
		return *override
	}
	return shared
}

// DatacenterFor returns the datacenter a failure domain lives in. Several
// failure domains may share one, which is why this is a lookup and not an index.
func (t *Topology) DatacenterFor(fd string) string {
	if t.datacenterBy == nil {
		return ""
	}
	return t.datacenterBy[fd]
}

// FailureDomainOf returns the failure domain that owns a host.
func (t *Topology) FailureDomainOf(host string) string {
	if t.fdByHost == nil {
		return ""
	}
	return t.fdByHost[host]
}

// HostsByFailureDomain returns the hosts of each failure domain.
func (t *Topology) HostsByFailureDomain() map[string][]string {
	out := make(map[string][]string, len(t.hostsByFD))
	for k, v := range t.hostsByFD {
		out[k] = append([]string(nil), v...)
	}
	return out
}

// UniqueClusters is the set of clusters to create, deduplicated, in first-seen
// order. Clusters itself stays per failure domain so hosts can be placed.
func (t *Topology) UniqueClusters() []string {
	seen := make(map[string]bool, len(t.Clusters))
	out := make([]string, 0, len(t.Clusters))
	for _, c := range t.Clusters {
		if !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	return out
}

// Derive validates the spec and computes the object names.
func Derive(env *v1alpha1.NestedEnvironment) (*Topology, error) {
	if err := Validate(env); err != nil {
		return nil, err
	}

	hostsOfFD := make(map[string][]string, len(env.Spec.FailureDomains))
	top := &Topology{
		Environment:  env.Name,
		VCenterVM:    env.Name + VCenterVMSuffix,
		hostsByFD:    make(map[string][]string, len(env.Spec.FailureDomains)),
		datacenterBy: make(map[string]string, len(env.Spec.FailureDomains)),
		fdByHost:     make(map[string]string),
		sizingBy:     make(map[string]v1alpha1.Sizing, len(env.Spec.Hosts)),
	}
	// Hosts keeps the CR's order; the lookup maps are filled from each host's
	// own failureDomain, so the two orders are independent.
	for _, h := range env.Spec.Hosts {
		top.Hosts = append(top.Hosts, h.Name)
		hostsOfFD[h.FailureDomain] = append(hostsOfFD[h.FailureDomain], h.Name)
		top.fdByHost[h.Name] = h.FailureDomain
		top.sizingBy[h.Name] = effectiveSizing(env.Spec.Sizing, h.Sizing)
	}

	seenDC := make(map[string]bool)
	seenNetwork := make(map[string]bool)
	for _, fd := range env.Spec.FailureDomains {
		top.FailureDomains = append(top.FailureDomains, fd.Name)
		top.datacenterBy[fd.Name] = fd.Datacenter
		if !seenDC[fd.Datacenter] {
			seenDC[fd.Datacenter] = true
			top.Datacenters = append(top.Datacenters, fd.Datacenter)
		}
		top.Clusters = append(top.Clusters, fd.Cluster)
		for _, host := range hostsOfFD[fd.Name] {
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
		return fmt.Errorf("metadata.name is required (the step sets it to CLUSTER_NAME, which prefixes host names)")
	}
	if strings.TrimSpace(spec.DeploymentTarget.Server) == "" {
		return fmt.Errorf("deploymentTarget.server is required")
	}
	if strings.TrimSpace(spec.DeploymentTarget.Datacenter) == "" {
		return fmt.Errorf("deploymentTarget.datacenter is required")
	}
	if strings.TrimSpace(spec.DeploymentTarget.ComputeCluster) == "" {
		return fmt.Errorf("deploymentTarget.computeCluster is required")
	}
	if strings.TrimSpace(spec.DeploymentTarget.Datastore) == "" {
		return fmt.Errorf("deploymentTarget.datastore is required")
	}
	if len(spec.DeploymentTarget.Networks) == 0 {
		return fmt.Errorf("deploymentTarget.networks must list at least one network")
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
	if e, v := version(env.Spec.Media.ESXi.Version), version(env.Spec.Media.VCenter.Version); e.newerThan(v) {
		return fmt.Errorf("media.esxi.version %q is newer than media.vcenter.version %q",
			spec.Media.ESXi.Version, spec.Media.VCenter.Version)
	}

	if spec.TimeoutSeconds != nil && *spec.TimeoutSeconds < 60 {
		return fmt.Errorf("timeoutSeconds must be at least 60, got %d", *spec.TimeoutSeconds)
	}
	switch spec.DatastoreSharing {
	case "", "Shared", "Dedicated":
	default:
		return fmt.Errorf("datastoreSharing must be Shared or Dedicated, got %q", spec.DatastoreSharing)
	}

	if len(spec.Hosts) == 0 {
		return fmt.Errorf("hosts: at least one host is required")
	}

	if len(spec.FailureDomains) == 0 {
		return fmt.Errorf("failureDomains must list at least one failure domain")
	}
	hostCount := make(map[string]int, len(spec.FailureDomains))
	seen := make(map[string]bool, len(spec.FailureDomains))
	for i, fd := range spec.FailureDomains {
		if strings.TrimSpace(fd.Name) == "" {
			return fmt.Errorf("failureDomains[%d].name is required", i)
		}
		if seen[fd.Name] {
			return fmt.Errorf("failureDomains[%d].name %q is a duplicate", i, fd.Name)
		}
		seen[fd.Name] = true
		if strings.TrimSpace(fd.Datacenter) == "" {
			return fmt.Errorf("failureDomains[%d].datacenter is required", i)
		}
		if strings.TrimSpace(fd.Cluster) == "" {
			return fmt.Errorf("failureDomains[%d].cluster is required", i)
		}
		if len(fd.Networks) == 0 {
			return fmt.Errorf("failureDomains[%d].networks must list at least one portgroup", i)
		}
		for j, n := range fd.Networks {
			if strings.TrimSpace(n) == "" {
				return fmt.Errorf("failureDomains[%d].networks[%d] is empty", i, j)
			}
		}
	}

	// Host names are VM names in the nested inventory, so they have to be
	// names vSphere can look up: see Host.Name's schema for why a path
	// separator is not allowed. The CRD checks this too; this is the check a
	// Go-constructed spec gets.
	seenHost := make(map[string]bool, len(spec.Hosts))
	vcenterVM := env.Name + VCenterVMSuffix
	for i, h := range spec.Hosts {
		if errs := validation.IsDNS1123Label(h.Name); len(errs) > 0 {
			return fmt.Errorf("hosts[%d].name %q is not a DNS-1123 label: %s", i, h.Name, strings.Join(errs, ", "))
		}
		if seenHost[h.Name] {
			return fmt.Errorf("hosts[%d].name %q is a duplicate", i, h.Name)
		}
		seenHost[h.Name] = true
		if h.Name == vcenterVM {
			return fmt.Errorf("hosts[%d].name %q is also the nested vCenter VM's name (metadata.name + %q), so it would never be provisioned as a host",
				i, h.Name, VCenterVMSuffix)
		}
		if !seen[h.FailureDomain] {
			return fmt.Errorf("hosts[%d].failureDomain %q is not one of failureDomains", i, h.FailureDomain)
		}
		hostCount[h.FailureDomain]++
	}
	for j, fd := range spec.FailureDomains {
		if hostCount[fd.Name] == 0 {
			return fmt.Errorf("failureDomains[%d].name %q has no hosts", j, fd.Name)
		}
	}

	// Sizing positive-ness is checked here rather than by the schema because a
	// host's effective value may come from either spec.sizing or its override.
	for i, h := range spec.Hosts {
		s := effectiveSizing(spec.Sizing, h.Sizing)
		if s.CPUs <= 0 {
			return fmt.Errorf("hosts[%d] %q: effective sizing.cpus must be positive, got %d", i, h.Name, s.CPUs)
		}
		if s.MemoryMiB <= 0 {
			return fmt.Errorf("hosts[%d] %q: effective sizing.memoryMiB must be positive, got %d", i, h.Name, s.MemoryMiB)
		}
		if s.DiskGiB <= 0 {
			return fmt.Errorf("hosts[%d] %q: effective sizing.diskGiB must be positive, got %d", i, h.Name, s.DiskGiB)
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

// vsphereVersion is a comparable vSphere version. Unknown components are zero.
type vsphereVersion struct {
	major, minor, patch int
	// known is false when the string could not be parsed, in which case no
	// comparison is made: versions are advisory.
	known bool
}

func (v vsphereVersion) newerThan(o vsphereVersion) bool {
	if !v.known || !o.known {
		return false
	}
	if v.major != o.major {
		return v.major > o.major
	}
	if v.minor != o.minor {
		return v.minor > o.minor
	}
	return v.patch > o.patch
}

// version parses a vSphere version string into comparable parts:
// "8.0u2c" -> {8,0,2}, "7.0.3.01400-22617221" -> {7,0,3}. Trailing build
// metadata after '-' is ignored, and an update designator ("uN") becomes the
// patch level, so 8.0u3 compares newer than 8.0u2c.
func version(s string) vsphereVersion {
	s = strings.TrimSpace(s)
	if s == "" {
		return vsphereVersion{}
	}
	// Drop build metadata.
	if i := strings.IndexByte(s, '-'); i >= 0 {
		s = s[:i]
	}

	var v vsphereVersion
	// Read the leading dotted numbers.
	end := 0
	for end < len(s) && (s[end] >= '0' && s[end] <= '9' || s[end] == '.') {
		end++
	}
	if end > 0 {
		parts := strings.Split(strings.Trim(s[:end], "."), ".")
		nums := make([]int, 0, len(parts))
		for _, p := range parts {
			if p == "" {
				continue
			}
			n, err := strconv.Atoi(p)
			if err != nil {
				return vsphereVersion{}
			}
			nums = append(nums, n)
		}
		v = vsphereVersion{known: true}
		v.major = nums[0]
		if len(nums) > 1 {
			v.minor = nums[1]
		}
		if len(nums) > 2 {
			v.patch = nums[2]
		}
	}

	// An update designator after the numbers carries the patch level.
	rest := s[end:]
	if u := strings.IndexAny(rest, "uU"); u >= 0 {
		d := u + 1
		start := d
		for d < len(rest) && rest[d] >= '0' && rest[d] <= '9' {
			d++
		}
		if d > start {
			if n, err := strconv.Atoi(rest[start:d]); err == nil {
				v.patch = n
				v.known = true
			}
		}
	}
	return v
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
	all = append(all, t.UniqueClusters()...)
	all = append(all, t.Hosts...)
	all = append(all, t.VCenterVM)
	all = append(all, ResourcePoolName)
	sort.Strings(all)
	return all
}
