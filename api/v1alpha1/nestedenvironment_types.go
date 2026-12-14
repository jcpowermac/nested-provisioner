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

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Condition types. Ready is only true when the environment the installer
// needs exists; Progressing is true while any phase is still converging;
// Degraded is true when a phase has failed and the reason names why.
const (
	ConditionReady       = "Ready"
	ConditionProgressing = "Progressing"
	ConditionDegraded    = "Degraded"
)

// Condition reasons. These are the vocabulary CI triages from, so they are
// intentionally narrow: a reason says which wait or which class of failure,
// never which object instance (that is status.objects).
const (
	ReasonProvisioned     = "Provisioned"
	ReasonTimeout         = "Timeout"
	ReasonDeletingBlocked = "DeletingBlocked"
)

// NestedEnvironmentSpec is the desired state of one nested environment.
//
// The spec is immutable: an environment is replaced, never resized.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable; delete and recreate the NestedEnvironment"
type NestedEnvironmentSpec struct {
	// lease is the vsphere-capacity-manager Lease this environment was handed.
	// It is provenance only: recorded in status so a human can see which lease
	// this environment came from, and read by nothing. Placement comes from
	// deploymentTarget alone (design §13.3).
	// +optional
	Lease LeaseReference `json:"lease,omitempty"`

	// credentialsSecret is a Secret in this object's namespace holding the
	// hosting vCenter credentials under the keys `<server>.username` and
	// `<server>.password`, the same contract cloud-provider-vSphere uses. The
	// server is spec.deploymentTarget.server, compared through
	// vsphere.CredentialKey.
	// +required
	CredentialsSecret corev1.LocalObjectReference `json:"credentialsSecret"`

	// deploymentTarget is where the appliances and hosts are deployed. It is the
	// whole truth about placement and every field in it is required (design
	// §13.3). Immutability comes from the rule on NestedEnvironmentSpec: the spec
	// is replaced, never edited, so a changed target can only arrive in a CR that
	// was created fresh, which Reconcile refuses against status.deploymentTarget.
	// +required
	DeploymentTarget DeploymentTarget `json:"deploymentTarget"`

	// media selects the vSphere builds to deploy. The version -> URL mapping is
	// the release step's business; the spec records what actually runs.
	// +required
	Media MediaSpec `json:"media"`

	// vcenter configures the nested vCenter appliance. When omitted the
	// defaults match what the Ansible deployed: domain vsphere.local, tiny.
	// +optional
	VCenter VCenterOptions `json:"vcenter,omitempty"`

	// sizing is the default hardware for every nested host. A host may
	// override it.
	// +required
	Sizing Sizing `json:"sizing"`

	// hosts declares the nested ESXi hosts by name. Hosts deploy concurrently,
	// so there is no deployment order to promise; every failure domain needs
	// at least one host.
	// +required
	// +kubebuilder:validation:MinItems=1
	// +listType=map
	// +listMapKey=name
	Hosts []Host `json:"hosts"`

	// datastoreSharing selects whether failure domains share one datastore
	// ("Shared") or each gets its own ("Dedicated").
	// +optional
	// +kubebuilder:validation:Enum:="Shared";"Dedicated"
	// +kubebuilder:default:="Shared"
	DatastoreSharing string `json:"datastoreSharing,omitempty"`

	// sharedDatastore names the datastore the failure domains share when
	// datastoreSharing is "Shared": one NFS export, mounted on every nested
	// host. When it is absent, "Shared" behaves as "Dedicated" does — the
	// failure domains use the per-host VMFS datastores.
	// +optional
	SharedDatastore *SharedDatastoreSpec `json:"sharedDatastore,omitempty"`

	// timeoutSeconds bounds the whole environment, from first reconcile to
	// Ready. CI steps must wait longer than this (they read it from here).
	// +optional
	// +kubebuilder:validation:Minimum=60
	// +kubebuilder:default=5400
	TimeoutSeconds *int32 `json:"timeoutSeconds,omitempty"`

	// failureDomains describes each nested failure domain. One nested
	// datacenter and cluster are created per entry.
	// +required
	// +kubebuilder:validation:MinItems=1
	// +listType=map
	// +listMapKey=name
	FailureDomains []FailureDomain `json:"failureDomains"`
}

// MediaSpec is the set of OVFs to deploy.
type MediaSpec struct {
	// esxi is the ESXi OVF deployed for every nested host.
	// +required
	ESXi OVFSource `json:"esxi"`

	// vcenter is the vCenter OVF deployed as the nested vCenter.
	// +required
	VCenter OVFSource `json:"vcenter"`
}

// OVFSource locates one OVF/OVA.
type OVFSource struct {
	// ovfURL is where the controller imports the OVF from: an http:// or
	// https:// URL with a host. A content-library item path is not accepted;
	// preflight fails a 4xx outright and retries 5xx and transport errors.
	// +required
	// +kubebuilder:validation:MinLength=1
	OVFURL string `json:"ovfURL"`

	// version records which vSphere build this OVF is. It is optional, used for
	// the ESXi<=vCenter check and for humans reading the object later.
	// +optional
	Version string `json:"version,omitempty"`
}

// VCenterOptions configures the nested vCenter appliance.
type VCenterOptions struct {
	// domain is the SSO domain name, the `domain` vApp property.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:default:="vsphere.local"
	Domain string `json:"domain,omitempty"`

	// deploymentOption is the vCenter t-shirt size, the
	// DeploymentOption.value vApp property.
	// +optional
	// +kubebuilder:validation:Enum:=tiny;small;medium;large;infrastructure
	// +kubebuilder:default:=tiny
	DeploymentOption string `json:"deploymentOption,omitempty"`
}

// DeploymentTarget is where this environment is provisioned: the hosting
// vCenter and the objects inside it the appliances and hosts are deployed into.
//
// It is the whole truth about placement. Nothing else — not a Lease, not a
// default — chooses or narrows it. The field names follow the VCSA installer's
// deployment target and openshift/api's VSpherePlatformTopology. failureDomains
// is not this: those describe the inventory created *inside* the nested vCenter,
// which does not exist yet at deploy time.
type DeploymentTarget struct {
	// server is the vCenter to provision into. Credentials are keyed per
	// vCenter, so this also selects them (design §13.3).
	// +required
	// +kubebuilder:validation:MinLength=1
	Server string `json:"server"`

	// datacenter is the datacenter basename to place appliances in.
	// +required
	// +kubebuilder:validation:MinLength=1
	Datacenter string `json:"datacenter"`

	// computeCluster is the compute cluster basename to place appliances in.
	// +required
	// +kubebuilder:validation:MinLength=1
	ComputeCluster string `json:"computeCluster"`

	// datastore is the datastore basename to place appliances in.
	// +required
	// +kubebuilder:validation:MinLength=1
	Datastore string `json:"datastore"`

	// networks are the portgroup basenames the appliances and hosts attach to.
	// The clone maps them onto the appliance's NICs in order, so the order
	// matters — hence atomic, not set: a set is unordered on the wire.
	// +required
	// +kubebuilder:validation:MinItems=1
	// +listType=atomic
	Networks []string `json:"networks"`
}

// FailureDomain is one nested failure domain.
//
// Datacenter and cluster are explicit rather than derived: production specs
// point several failure domains at the same datacenter and cluster (the
// host-groups platform file does exactly that), so a failure domain is a
// placement inside the nested inventory, not a datacenter of its own.
type FailureDomain struct {
	// name is the failure domain name, used for zone labels and host groups.
	// +required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// datacenter is the nested datacenter this failure domain lives in.
	// Several failure domains may share one.
	// +required
	// +kubebuilder:validation:MinLength=1
	Datacenter string `json:"datacenter"`

	// cluster is the nested cluster this failure domain lives in, as a name or
	// an inventory path. Several failure domains may share one.
	// +required
	// +kubebuilder:validation:MinLength=1
	Cluster string `json:"cluster"`

	// networks are the portgroups the nested hosts attach to, in order.
	// +required
	// +kubebuilder:validation:MinItems=1
	// +listType=atomic
	Networks []string `json:"networks"`
}

// Sizing is the hardware of one nested ESXi host.
// SharedDatastoreSpec describes the shared datastore to mount on every nested
// host when datastoreSharing is "Shared".
type SharedDatastoreSpec struct {
	// nfs is the NFS export to mount. It is the only shared datastore kind the
	// reference provisioner creates (create_datastore.yml:55-64).
	// +required
	NFS *NFSSpec `json:"nfs"`
}

// NFSSpec is one NFS export.
type NFSSpec struct {
	// server is the NFS server's hostname or IP address.
	// +required
	// +kubebuilder:validation:MinLength=1
	Server string `json:"server"`

	// path is the export path on the server, starting with "/".
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern=`^/.*`
	Path string `json:"path"`

	// type is the NFS protocol version. The reference mounts nfs41.
	// +optional
	// +kubebuilder:validation:Enum:="nfs3";"nfs41"
	// +kubebuilder:default:="nfs41"
	Type string `json:"type,omitempty"`

	// access is whether the mount is ReadOnly or ReadWrite. The reference's
	// nfs_ro variable is never passed to its module (create_datastore.yml:55-64),
	// so its mounts are read-write; the field exists because the export it
	// names is advertised as read-only and a mismatch there is worth seeing.
	// +optional
	// +kubebuilder:validation:Enum:="ReadOnly";"ReadWrite"
	// +kubebuilder:default:="ReadWrite"
	Access string `json:"access,omitempty"`
}

type Sizing struct {
	// cpus is the number of vCPUs.
	// +required
	// +kubebuilder:validation:Minimum=1
	CPUs int32 `json:"cpus"`

	// memoryMiB is the memory in mebibytes.
	// +required
	// +kubebuilder:validation:Minimum=2048
	MemoryMiB int32 `json:"memoryMiB"`

	// diskGiB is the size of the host's VMFS datastore disk in gibibytes.
	// The fabric step identifies that disk by size, so it must exceed the
	// appliance's own boot disks.
	// +required
	// +kubebuilder:validation:Minimum=20
	DiskGiB int32 `json:"diskGiB"`
}

// Host is one nested ESXi host.
type Host struct {
	// name is the host's name, which is also its VM name in the nested
	// inventory. Ownership is still by label, not by this name.
	//
	// It must be a DNS-1123 label because vSphere is looked up by name and
	// treats "/" as an inventory path separator: a name containing one would
	// resolve somewhere else, or not at all.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`

	// failureDomain is the name of the failure domain this host belongs to.
	// +required
	// +kubebuilder:validation:MinLength=1
	FailureDomain string `json:"failureDomain"`

	// sizing overrides spec.sizing for this host only.
	// +optional
	Sizing *Sizing `json:"sizing,omitempty"`
}

// LeaseReference refers to a vspherecapacitymanager.splat.io/v1 Lease. In this
// spec it is provenance: a record of what was handed over, not an input.
type LeaseReference struct {
	// name is the Lease's name.
	// +required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// namespace is the Lease's namespace, recorded as given. Nothing resolves
	// it: this type is provenance, not a lookup.
	// +optional
	Namespace string `json:"namespace,omitempty"`
}

// NestedEnvironmentStatus is the observed state of one nested environment.
type NestedEnvironmentStatus struct {
	// observedGeneration is the spec generation this status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// lastSyncTime is when the controller last successfully talked to vSphere.
	// CI uses it to reject a stale Ready.
	// +optional
	LastSyncTime *metav1.Time `json:"lastSyncTime,omitempty"`

	// conditions summarise the environment. Ready, Progressing and Degraded
	// are the only types.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`

	// topology reports the observed counts. They are derived from the spec and
	// reported here rather than configured there.
	// +optional
	Topology ObservedTopology `json:"topology,omitempty"`

	// objects is an observation log of the vSphere objects this environment
	// owns, one entry per object. It is not an ownership record: ownership is
	// the nested.openshift.io/owner label plus the finalizer.
	// +optional
	// +listType=map
	// +listMapKey=kind
	// +listMapKey=name
	Objects []ObservedObject `json:"objects,omitempty"`

	// vcenter is the nested vCenter this environment created.
	// +optional
	VCenter *ObservedVCenter `json:"vcenter,omitempty"`

	// leaseRef records the Lease this environment was handed, so the provenance
	// survives for a human even when the Lease itself is gone. Nothing reads it
	// (design §13.3).
	// +optional
	LeaseRef *LeaseReference `json:"leaseRef,omitempty"`

	// deploymentTarget is the target this environment was first built against.
	// Recorded so a spec that later disagrees is refused instead of building a
	// second environment beside the first. The spec rule already makes an update
	// impossible; this catches the one path it cannot — a CR deleted and recreated
	// against a different inventory, which is a create with no oldSelf to compare.
	// +optional
	DeploymentTarget *DeploymentTarget `json:"deploymentTarget,omitempty"`
}

// ObservedTopology is the observed shape of the nested environment.
type ObservedTopology struct {
	// datacenters is the number of nested datacenters.
	// +optional
	Datacenters int32 `json:"datacenters,omitempty"`

	// clusters is the number of nested clusters: one per failure domain, so
	// domains that share a cluster are each counted.
	// +optional
	Clusters int32 `json:"clusters,omitempty"`

	// hosts is the total number of nested ESXi hosts across all failure domains.
	// +optional
	Hosts int32 `json:"hosts,omitempty"`
}

// ObservedObject is one vSphere object owned by this environment.
type ObservedObject struct {
	// kind is the vSphere object type.
	// +required
	// +kubebuilder:validation:Enum:=VirtualMachine;HostSystem;Datacenter;Cluster;Datastore;Dvs;PortGroup;ResourcePool;HostGroup;Tag;DvsHostMember
	Kind string `json:"kind"`

	// name is the object's name, derived from the environment name.
	// +required
	Name string `json:"name"`

	// managedObjectID is the vSphere MoID once the object exists.
	// +optional
	ManagedObjectID string `json:"managedObjectID,omitempty"`

	// address is the object's IP, for objects that have one. The per-host
	// datastores are named Datastore-<host IP> by the Ansible, so this is what
	// makes that name verifiable instead of assumed.
	// +optional
	Address string `json:"address,omitempty"`

	// deadline is when the controller next looks at this object: the in-memory
	// requeue dies with a controller restart, and this is what survives it
	// (design §14.3).
	// +optional
	Deadline *metav1.Time `json:"deadline,omitempty"`

	// conditions describe this object's progress.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`
}

// ObservedVCenter is the nested vCenter the installer will talk to.
type ObservedVCenter struct {
	// server is the address the installer should use for this vCenter.
	// +optional
	Server string `json:"server,omitempty"`

	// address is the nested vCenter's IP.
	// +optional
	Address string `json:"address,omitempty"`

	// caCert is the nested vCenter's CA certificate in PEM form.
	// +optional
	CACert string `json:"caCert,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:path=nestedenvironments,scope=Namespaced,shortName=nestedenv
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.type=="Degraded")].reason`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// NestedEnvironment is one nested ESXi + vCenter environment.
type NestedEnvironment struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec is the desired environment.
	// +required
	Spec NestedEnvironmentSpec `json:"spec"`
	// status is the observed environment.
	// +optional
	Status NestedEnvironmentStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// NestedEnvironmentList is a list of NestedEnvironment.
type NestedEnvironmentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	// items are the environments.
	// +required
	Items []NestedEnvironment `json:"items"`
}

func init() {
	SchemeBuilder.Register(&NestedEnvironment{}, &NestedEnvironmentList{})
}
