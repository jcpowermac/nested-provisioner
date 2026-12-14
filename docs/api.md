# NestedEnvironment API reference

The CRD is the whole API: `api/v1alpha1/nestedenvironment_types.go` and
`config/crd/bases/nested.openshift.io_nestedenvironments.yaml` are the sources, and this page is the
field-by-field reading of them. For *why* the fields are shaped this way see `docs/design.md` §13.3;
for how to build and deploy see `docs/developing.md`. A complete object is in
[`examples/nestedenvironment.yaml`](../examples/nestedenvironment.yaml).

| | |
|---|---|
| Group / version / kind | `nested.openshift.io/v1alpha1`, `NestedEnvironment` |
| List kind | `NestedEnvironmentList` |
| Plural / singular / short name | `nestedenvironments` / `nestedenvironment` / `nestedenv` |
| Scope | Namespaced — and it must be the controller's persistent namespace (`vsphere-infra-helpers`), never a `ci-op-*` namespace (design §13.3) |
| Subresources | `status` |

Printer columns (`oc get nestedenv`):

| Column | Source |
|---|---|
| `Ready` | `.status.conditions[?(@.type=="Ready")].status` |
| `Reason` | `.status.conditions[?(@.type=="Degraded")].reason` — empty unless the environment is degraded |
| `Age` | `.metadata.creationTimestamp` |

## `spec` is immutable

The spec carries a root CEL rule, `self == oldSelf`, with the message
`spec is immutable; delete and recreate the NestedEnvironment`. Any edit to any field of `spec` is
rejected by the API server. To change a running environment, delete the object and create another:
hosts, failure domains and sizing all feed the names and the teardown plan, so resizing in place would
silently redefine what teardown means (design §13.3). `status` is separately writable through the
status subresource, so an `oc apply` of the spec never races the controller's status writes.

The rule cannot see a *create*, so the controller covers the one case it misses: the target it built
against is recorded in `status.deploymentTarget`, and a recreated CR that names a different inventory
is refused with `Degraded/InvalidSpec` naming both. Converging it would clone a second set of hosts in
the new inventory and leave the first running, where no teardown path would look for it.

Metadata-side, the controller adds a `nested.openshift.io/owner: <metadata.name>` label to every
vSphere object it creates, and a finalizer; neither is part of the spec, and both are what teardown
uses. The step also sets the `nested.openshift.io/job-namespace` label; the controller copies it onto
every VM it creates (as the `nested.openshift.io/job-namespace` annotation), because the GC sweep's
second gate is "that namespace is gone" (design §14.6).

## `spec`

Ten top-level fields.

| Field | Type | Required | Default | Validation | Meaning |
|---|---|---|---|---|---|
| `deploymentTarget` | `DeploymentTarget` | yes | — | every field required | where the appliances and hosts are deployed: the *hosting* vCenter and inventory |
| `credentialsSecret` | `corev1.LocalObjectReference` | yes | — | — | a Secret **in this object's namespace** with keys `<server>.username` and `<server>.password` for the *hosting* vCenter |
| `lease` | `LeaseReference` | no | absent | — | the `vspherecapacitymanager.splat.io/v1` `Lease` this environment was handed. **Provenance only**: recorded in `status.leaseRef`, read by nothing |
| `media` | `MediaSpec` | yes | — | — | which ESXi and vCenter builds to deploy |
| `vcenter` | `VCenterOptions` | no | see below | — | nested vCenter appliance options |
| `sizing` | `Sizing` | yes | — | — | default hardware for every nested ESXi host |
| `hosts` | `[]Host` | yes | — | `minItems: 1`, list map keyed by `name` | the nested ESXi hosts |
| `datastoreSharing` | `string` | no | `Shared` | enum `Shared`\|`Dedicated` | whether failure domains share a datastore or get their own. Validated, **not implemented**: the fabric step creates one VMFS datastore per host regardless |
| `timeoutSeconds` | `*int32` | no | `5400` | `minimum: 60` | whole-environment budget, from first reconcile to `Ready` |
| `failureDomains` | `[]FailureDomain` | yes | — | `minItems: 1`, list map keyed by `name` | the nested failure domains |

### `lease` (`LeaseReference`)

| Field | Type | Required | Default | Validation | Meaning |
|---|---|---|---|---|---|
| `name` | `string` | no | `""` | `minLength: 1` when set | the Lease's name |
| `namespace` | `string` | no | `""` | — | the Lease's namespace, recorded as given |

**Optional, and read by nothing.** The operator does not fetch the `Lease` object: not for placement,
not for credentials, not for capacity, not for gating, not for teardown, and not for the sweep. When
the field is set it is copied to `status.leaseRef` so a human can trace which lease was handed over.
An environment with no `lease` provisions exactly like one with it — which is what lets this operator
run outside vsphere-capacity-manager.

### `credentialsSecret`

`{name: <secret>}`. Required, and the referenced Secret must be in the same namespace as the CR: it is a
`LocalObjectReference`, so there is no namespace field. The secret is written by hand (no VSO, no CSI
projection), which is why an auth failure surfaces as `Degraded` rather than being retried silently.

The CRD schema makes `name` optional (`default: ""`) because that is how Kubernetes defines
`LocalObjectReference`; the controller's `platform.Validate` rejects an empty name, so an applied
`credentialsSecret: {}` is created and then reported `Degraded` with reason `InvalidSpec`.

### `deploymentTarget` (`DeploymentTarget`)

| Field | Type | Required | Default | Validation | Meaning |
|---|---|---|---|---|---|
| `server` | `string` | yes | — | `minLength: 1` | the hosting vCenter. Also selects the credential pair |
| `datacenter` | `string` | yes | — | `minLength: 1` | the datacenter basename to place the appliances in |
| `computeCluster` | `string` | yes | — | `minLength: 1` | the compute cluster basename |
| `datastore` | `string` | yes | — | `minLength: 1` | the datastore basename |
| `networks` | `[]string` | yes | — | `minItems: 1`, `listType: atomic` | portgroup basenames to attach to, in NIC order |

It is the **whole truth about placement**, and there is nothing to narrow it: the CR names the vCenter,
datacenter, cluster, datastore and portgroups, and `vsphere.ResolveFor` builds the connection target
from exactly those, reading only the credential Secret. No `Lease` participates.

Paths are accepted and reduced to their basename (`/DC0/host/DC0_C0` → `DC0_C0`). `networks` keeps the
order given, because the clone maps the list onto the appliance's NICs positionally.

`server` is also the credential selector: the Secret is keyed by `vsphere.CredentialKey(server)` — the
spelling without scheme, userinfo or path — so `https://vc.example.com/sdk` reads
`vc.example.com.username`. Any userinfo in the spelling is stripped from the connection URL before
connecting, because govmomi prefers URL credentials over `Username`/`Password` and would otherwise
bypass the Secret.

`spec.failureDomains` is **not** the deployment target: those describe the datacenter, cluster and
portgroups this operator creates *inside* the nested vCenter, which does not exist yet when the
appliances are deployed.

### `media` (`MediaSpec`)

| Field | Type | Required | Default | Validation | Meaning |
|---|---|---|---|---|---|
| `esxi` | `OVFSource` | yes | — | — | the OVF deployed for every nested host |
| `vcenter` | `OVFSource` | yes | — | — | the OVF deployed as the nested vCenter |

`OVFSource`:

| Field | Type | Required | Default | Validation | Meaning |
|---|---|---|---|---|---|
| `ovfURL` | `string` | yes | — | `minLength: 1`; must be an `http`/`https` URL with a host | where the OVF is imported from |
| `version` | `string` | no | `""` | — | which vSphere build this OVF is; advisory, used for the ESXi ≤ vCenter check and for humans reading the object later |

The version → URL mapping belongs to the release step (`VCENTER_VERSION`); the CR records the OVF that
actually ran, so a new vSphere build needs no controller change.

### `vcenter` (`VCenterOptions`)

| Field | Type | Required | Default | Validation | Meaning |
|---|---|---|---|---|---|
| `domain` | `string` | no | `vsphere.local` | `minLength: 1` | SSO domain, the `domain` vApp property |
| `deploymentOption` | `string` | no | `tiny` | enum `tiny`\|`small`\|`medium`\|`large`\|`infrastructure` | appliance t-shirt size, the `DeploymentOption.value` vApp property |

### `sizing` (`Sizing`)

The same three fields are required on a per-host override (`hosts[].sizing`), which replaces the whole
struct rather than merging field by field — an override missing `memoryMiB` is rejected by the schema.

| Field | Type | Required | Default | Validation | Meaning |
|---|---|---|---|---|---|
| `cpus` | `int32` | yes | — | `minimum: 1` | vCPUs per nested host |
| `memoryMiB` | `int32` | yes | — | `minimum: 2048` | memory per nested host, MiB |
| `diskGiB` | `int32` | yes | — | `minimum: 20` | size of the host's VMFS data disk, GiB (see [the disk floor](#the-20-gib-disk-floor)) |

### `hosts[]` (`Host`)

| Field | Type | Required | Default | Validation | Meaning |
|---|---|---|---|---|---|
| `name` | `string` | yes | — | `minLength: 1`, `maxLength: 63`, pattern `^[a-z0-9]([-a-z0-9]*[a-z0-9])?$` (DNS-1123 label) | the host's name, which is also its VM name in the nested inventory |
| `failureDomain` | `string` | yes | — | `minLength: 1` | the `failureDomains[].name` this host belongs to |
| `sizing` | `*Sizing` | no | `spec.sizing` | same bounds as `Sizing` | per-host hardware override |

The `name` has to be a DNS-1123 label because vSphere resolves hosts by name and treats `/` as an
inventory path separator; a name containing one would resolve to a different object, or to nothing.
Ownership is the owner label, not this name.

`hosts` is a `listType: map` keyed by `name`, so names are unique by construction and the API server
does not treat the list as ordered, even though the Go godoc says "in the order they are deployed".
Nothing in the controller depends on host order.

### `failureDomains[]` (`FailureDomain`)

| Field | Type | Required | Default | Validation | Meaning |
|---|---|---|---|---|---|
| `name` | `string` | yes | — | `minLength: 1` | the failure domain's name; becomes a zone label and a DRS host group name |
| `datacenter` | `string` | yes | — | `minLength: 1` | the **nested** datacenter this domain lives in (not the leased one) |
| `cluster` | `string` | yes | — | `minLength: 1` | the **nested** cluster, as a name or an inventory path; the last path element is the name |
| `networks` | `[]string` | yes | — | `minItems: 1`, `listType: atomic`, elements non-empty | portgroups the nested hosts attach to, in order — the NIC order the clone maps |

`datacenter` and `cluster` are explicit rather than derived because production specs point several
failure domains at one datacenter and cluster (`cidatacenter-nested-0`/`cicluster-nested-0`). One nested
datacenter and cluster is created per *distinct* value, and the object counts are reported in
`status.topology`.

`networks` is `listType: atomic` because the code uses it positionally: the Nth entry is attached to
the OVF's Nth network (wrapping if there are fewer entries than networks). Order survives merges; list
each portgroup once, because duplicates are what the mapping cannot resolve.

## Rules the schema cannot express

`platform.Validate` (`internal/platform/topology.go`) runs on every reconcile — before anything is
touched in vSphere — and reports the first violation. A failure here is `Degraded` with reason
`InvalidSpec`, and it never blocks teardown, which falls back to the owner label.

| Rule | Message |
|---|---|
| `metadata.name` non-empty | the name is the vCenter VM's prefix (`<name>-vcenter`), so it is required even though the schema allows any name |
| `lease.name`, `credentialsSecret.name` non-empty | the schema's `LocalObjectReference` quirk above |
| each `media.*.ovfURL` parses as `http`/`https` **with a host** | `must be http(s), got scheme …` / `has no host` |
| `media.esxi.version` not newer than `media.vcenter.version` | an ESXi newer than its vCenter is not a supported pair. Unparseable or empty versions pass: versions are advisory, and a new build must not need a code change |
| `timeoutSeconds >= 60` | mirrors the schema, for Go-constructed objects |
| `datastoreSharing` is `Shared`/`Dedicated` | mirrors the enum |
| at least one host, at least one failure domain | `hosts: at least one host is required` |
| **every failure domain has at least one host** | `failureDomains[i].name "x" has no hosts` — an empty domain would produce a cluster and host group with nothing in it |
| **a host's `failureDomain` exists** | `hosts[i].failureDomain "x" is not one of failureDomains` |
| failure domain names are unique; `datacenter`, `cluster` non-empty; `networks` non-empty with no empty element | — |
| **host names are DNS-1123 labels, and unique** | `… is not a DNS-1123 label` / `… is a duplicate` |
| **no host named `<metadata.name>-vcenter`** | that is the nested vCenter VM's name (`platform.VCenterVMSuffix`), so the host would never be provisioned |
| effective sizing positive | the effective value may come from `spec.sizing` or the host override, so it is checked per host |

### The 20 GiB disk floor

`diskGiB` (and any `hosts[].sizing.diskGiB`) has `minimum: 20`. The disk is unit 2 of the ESXi
appliance VM and the fabric step finds it **by size** — it asks vSphere for a disk of at least
`diskGiB` so it never formats one of the appliance's own boot disks (`internal/phase/fabric/vsphere.go`,
`EnsureDatastores`). A value close to the appliance's boot-disk sizes would make that selection
ambiguous, so the schema refuses anything under 20 GiB.

## What the operator reads from vSphere

`spec.deploymentTarget` is the *hosting* placement; the datacenter and cluster in
`spec.failureDomains[]` are the ones this operator creates **inside** the nested vCenter, which does not
exist yet when the appliances are cloned. Conflating the two is the most common misreading of this API.

Preflight proves the target before anything is cloned: the vCenter answers and authenticates, and the
named datacenter, compute cluster, datastore and networks exist, each reported by path
(`preflight/DatacenterMissing`, `ClusterMissing`, `DatastoreMissing`, `NetworkMissing`). Nothing about
capacity, cpu, memory or storage is read from anywhere: hardware is `spec.sizing` and `spec.hosts[]`.

## `status`

Eight top-level fields. Written only through the status subresource; only the controller writes them.

| Field | Type | Set by | Meaning |
|---|---|---|---|
| `observedGeneration` | `int64` | every pass that writes status | the `metadata.generation` this status describes. Since `spec` is immutable it changes at most once, but a status older than the object still signals a pass that never completed |
| `lastSyncTime` | `*metav1.Time` | only when the pass actually talked to vSphere | when the controller last reached vSphere. Absent or stale means "do not trust `Ready`" — CI uses it to reject a stale result. Not updated on `InvalidSpec` or `Timeout`, which never reach vSphere |
| `conditions` | `[]metav1.Condition` | reconciler | summary of the environment; see below |
| `topology` | `ObservedTopology` | each pass with a valid spec | observed counts: `datacenters`, `clusters`, `hosts` — derived from `spec`, never configured there. `datacenters` counts *distinct* values; `clusters` counts one per failure domain, so two failure domains sharing one cluster report `2`; `hosts` counts hosts |
| `objects` | `[]ObservedObject` | each pass, merged | an observation log of the vSphere objects this environment owns. Not an ownership record — that is the owner label plus the finalizer |
| `vcenter` | `*ObservedVCenter` | the vcenter phase | the nested vCenter the installer talks to |
| `leaseRef` | `*LeaseReference` | any pass where `spec.lease.name` is set | the Lease this environment was handed, recorded as provenance. Nothing reads it back |
| `deploymentTarget` | `*DeploymentTarget` | the first pass | the target this environment was built against. A recreated CR naming a different inventory is refused with `Degraded/InvalidSpec`; an in-place edit never reaches the controller, because the API server rejects it |

### `conditions`

`[]metav1.Condition`, `listType: map` keyed by `type`. Four types are produced:

| Type | Status | Reason | Meaning |
|---|---|---|---|
| `Ready` | `True` | `Provisioned` | every phase has converged; `.status.vcenter.address` and `.caCert` are usable |
| `Ready` | `False` | any reason below, transient or failing | not usable yet |
| `Progressing` | `True` | `<phase>` or `<phase>/<check>` | a phase still has work; the reason names the phase, and the check inside it when the phase has one |
| `Progressing` | `False` | `Provisioned` (converged) or a failing reason | nothing is converging |
| `Degraded` | `True` | a failing reason below | a phase failed, the spec is invalid, the budget is spent, or teardown is blocked. The condition is **removed**, not set False, when the environment recovers |
| `Provisioned` | `True` | `Provisioned` | controller-internal "has converged at least once"; set on full success, never set False. Not used by the printer columns or by `oc wait` |

Reason vocabulary — these are the strings that appear in `.status.conditions[].reason` and therefore
the `REASON` column. A *transient* reason is a wait that can clear on its own: it is published on
`Progressing` only, with `Ready=False` and no `Degraded`, so a blip does not read as a broken
environment.

| Reason | Set on | Means |
|---|---|---|
| `preflight/OVFUnreachable` | Progressing (transient, retried every 30s) | an OVF URL did not answer: 5xx, DNS, refused, TLS or a timeout |
| `preflight/OVFNotFound` | Degraded | an OVF URL answered 4xx, which waiting will not fix |
| `preflight/VCenterUnreachable` | Degraded, or Progressing (transient) when the credential Secret cannot be read yet | the hosting vCenter did not answer or rejected the credentials. The cached session is dropped so the next pass authenticates again |
| `preflight/CredentialsMissing` | Degraded | the credential Secret exists but has no `<server>.username`/`<server>.password` pair for `spec.deploymentTarget.server`: a misspelled server or a missing key, which waiting cannot fix |
| `preflight/DatacenterMissing` | Degraded | `spec.deploymentTarget.datacenter` does not exist |
| `preflight/ClusterMissing` | Degraded | `spec.deploymentTarget.computeCluster` does not exist in that datacenter |
| `preflight/DatastoreMissing` | Degraded | `spec.deploymentTarget.datastore` does not exist |
| `preflight/NetworkMissing` | Degraded | a `spec.deploymentTarget.networks` entry does not exist |
| `vms` / `vcenter` / `fabric` | Progressing | that phase is converging and did not name a more specific check |
| `PhaseFailed` | Degraded | a phase failed without naming its check |
| `InvalidSpec` | Degraded | `platform.Validate` rejected the spec; the message names the field. Also covers a recreated CR whose `spec.deploymentTarget` differs from `status.deploymentTarget` |
| `Timeout` | Degraded | `spec.timeoutSeconds` elapsed since `metadata.creationTimestamp` |
| `DeletingBlocked` | Degraded, and also on `Ready`/`Progressing` during teardown | teardown cannot reach vSphere; retried for 30 minutes, then the finalizer is released and the label sweep takes over |

The vocabulary above is exactly what `api/v1alpha1` declares: the four aspirational reasons an earlier
revision carried (`Provisioning`, `WaitingForGuestIP`, `WaitingForVCenterAPI`, `AuthFailed`) were never
produced by any code path and have been deleted. Design §13.3 sketches a per-object vocabulary
(`Created`, `GuestIP`, `Tools`, `AddedAsHost`, reason `GuestReportedAddress`) that the implementation
also does not use — the per-object types below are the real ones.

### `objects[]` (`ObservedObject`)

`listType: map` keyed by `kind` + `name`. On a full pass the list is pruned to what was observed; on a
partial pass earlier entries are kept, because the phases that did not run still own them.

| Field | Type | Meaning |
|---|---|---|
| `kind` | `string`, enum | one of `VirtualMachine`, `HostSystem`, `Datacenter`, `Cluster`, `Datastore`, `Dvs`, `PortGroup`, `ResourcePool`, `HostGroup`, `Tag`, `DvsHostMember` |
| `name` | `string` | the object's name in the nested inventory. Hosts are reported as `HostSystem` **by IP address**, because that is how they are added to the nested vCenter; datastores are `Datastore-<host IP>`; the switch is `dvSwitch-nested-<datacenter>`; portgroups carry the `spec.failureDomains[].networks` name; the resource pool is `ipi-ci-clusters`; tags are the zone and region; host groups are the failure domain names; the vCenter and each host VM are `<metadata.name>-vcenter` / `<host name>` |
| `managedObjectID` | `string` | the vSphere MoID, once it exists. Populated for the ESXi host VMs only; the vCenter appliance is reported by name |
| `address` | `string` | the object's IP where it has one — the field `fabric` reads to know where to add a host, and what makes `Datastore-<IP>` verifiable rather than assumed. A link-local address is ignored: it means "no DHCP lease", not "this host is reachable" |
| `deadline` | `*metav1.Time` | when the controller next looks at this object: the in-memory requeue dies with a controller restart, and this is what survives it (design §14.3). Stamped while a phase is converging and on the degraded retry; cleared when the environment converges. The enforced deadlines remain `spec.timeoutSeconds` and the teardown grace period |
| `conditions` | `[]metav1.Condition` | per-object progress; the types depend on `kind` |

Per-object condition types, as implemented:

| `kind` | Type | Reasons |
|---|---|---|
| `VirtualMachine` (host) | `PoweredOn` | `PoweredOn`, `PoweredOff` |
| `VirtualMachine` (host) | `AddressKnown` | `Known`, `Waiting`, `NoLease` (the guest reported no DHCP lease) |
| `VirtualMachine` (vCenter appliance) | `PoweredOn` | `PoweredOn`, `PoweredOff` |
| `VirtualMachine` (vCenter appliance) | `APIReady` | `APIAvailable`, `APINotAvailable` |
| every fabric object (`Datacenter`, `Cluster`, `ResourcePool`, `HostSystem`, `Datastore`, `Dvs`, `DvsHostMember`, `PortGroup`, `Tag`, `HostGroup`) | `Configured` | `Converged` |

A fabric object appears in `objects[]` only once it has been configured; a host VM appears as soon as it
has been observed, with `AddressKnown` telling you whether it is usable yet.

### `vcenter` (`ObservedVCenter`)

| Field | Type | Meaning |
|---|---|---|
| `server` | `string` | the address the installer should use. Currently the same value as `address`: the step converts the IP to a PTR record itself |
| `address` | `string` | the nested vCenter's IP |
| `caCert` | `string` | the nested vCenter's CA certificate, PEM. This replaces the old `additional_ca_cert.pem` hand-off and is the other value the installer needs |

Both `address` and `caCert` must be non-empty before the vcenter phase reports done; neither alone is
sufficient. `status.vcenter` is absent until the appliance's API answers.

## Known limits

- `datastoreSharing: "Shared"` now means something: `spec.sharedDatastore.nfs` is mounted on every
  host, named after the export path's last component. Without it, Shared behaves as Dedicated — one
  VMFS datastore per host.
- **The data disk must not live on a vSAN-backed datastore**: vSAN rejects the SCSI-2 reservations
  VMFS creation needs, and the failure surfaces as a blank "An error occurred during host
  configuration" (vmkernel: `FSS: type [vmfs6] => Not supported`). Place the environment on
  non-vSAN storage, or set `/VSAN/FakeSCSIReservations=1` on the hosting hosts.
- OVF import from a content-library path is not supported — `media.*.ovfURL` must be an `http`/`https`
  URL with a host, which its godoc says outright.

## Credentials

The referenced Secret is read with **one credential pair per vCenter**, keyed by
`spec.deploymentTarget.server`, which is the shape the cluster's own
`kube-system/vsphere-creds` uses:

```yaml
data:
  vcenter-130.ci.ibmc.devcluster.openshift.com.username: YWRtaW5pc3RyYXRvckB2c3BoZXJlLmxvY2Fs
  vcenter-130.ci.ibmc.devcluster.openshift.com.password: <base64>
```

A secret with only a flat `username`/`password` does not work: with more than one
vCenter in the secret there is no way to tell which pair is meant, so the operator
requires `spec.deploymentTarget.server` to name it. The sweep's Secret is the same
shape, and its key set is also which vCenters the sweep scans (design §14.6).
