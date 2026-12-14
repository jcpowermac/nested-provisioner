# Design: `nested-provisioner`

| | |
|---|---|
| **Status** | Draft — for review. §13 adds the operator variant; §2 corrected |
| **Runs from** | OpenShift CI (Prow / `ci-operator`), step `ipi-conf-vsphere-nested` |
| **Language** | Go |
| **State** | No state file. Desired state is the CR (§13) or the computed names (§5.3); neither records ownership |
| **Code reuse** | `cluster-api-provider-vsphere` (`pkg/session`, `pkg/services/govmomi/*`), `vm-operator` (`pkg/providers/vsphere/*`, `pkg/util/vsphere/client`) |

---

## 1. Problem

CI's vSphere jobs need a vCenter and a set of ESXi hosts to test against, and there is no physical
lab to give them one. The environment has to be *built*: appliance VMs deployed from OVA, a vCenter
configured, hosts added to clusters, datastores formatted, a distributed switch and its portgroups
created, tags and DRS host groups put in place, and then the whole thing torn down again when the job
ends.

What makes that hard is not any single step. It is that the work is long (20-40 minutes), it happens
against infrastructure shared with every other job, it fails in ways that only show up one step later,
and it has to be repeatable thousands of times without leaking a VM, a datastore or a session.

The requirements that follow from that:

- **Ownership must be derivable.** A job that dies mid-provision must not leave an environment nobody
  can find, and teardown must work without having witnessed the create.
- **Progress must be observable.** "It is still going" and "it is stuck on this host" are different
  facts, and CI has to be able to tell them apart from a single object.
- **Failure must not be fatal.** A vCenter that is briefly unreachable, an appliance that boots slowly
  and a host that takes minutes to connect are all normal. None of them should fail a job outright.
- **Concurrency is the point.** Hosts are independent; a four-host environment should not cost four
  times the wall clock, and one environment must never touch another's objects.

The design answers all four with one decision: **the environment is a Kubernetes object, and a
controller reconciles it.**

---

## 2. Constraints (what the CI harness permits)

All of the following were verified in `openshift/release` and are the reason the design looks the
way it does.

| Constraint | Evidence | Consequence |
|---|---|---|
| Each step runs in **its own pod** | `ci-operator` semantics; the nested provisioner reads `$SHARED_DIR/LEASE_single.json` written by an earlier step in a different pod (`ipi-conf-vsphere-nested-commands.py:50`) | No shared filesystem, no long-lived process across steps |
| `SHARED_DIR` is a **1 MiB Kubernetes Secret** that carries **flat files only** | `ci-operator/step-registry/openshift-observability/qe-agent/README.md:5,144,157-190` | Cannot hold an IaC state tree; cannot hold a large inventory. Small JSON/YAML only |
| `ARTIFACT_DIR` is uploaded to GCS **after** the step and is not shared | same README, artifact upload section | Good for logs, useless as a state or inter-step channel |
| A step pod gets **in-cluster SA credentials to the build farm** and administers **its own namespace**; it cannot install cluster-scoped objects | `…/ipi/install/rbac/ipi-install-rbac-commands.sh:7-15` (unsets `$KUBECONFIG`, then creates RoleBindings in `${NAMESPACE}`); CRD install from a step is written to tolerate failure: `…/openshift-tests-extension/admission-crd-install/…-commands.sh:20-28` | A step **can** create namespaced CRs — the supported way to drive a persistent controller (§13) |
| A **persistent controller** on the build farm is installed by GitOps manifests in `openshift/release`, applied by per-cluster applyconfig periodics — not by a step | `clusters/build-clusters/build-shared/ci-ns-ttl-controller/`, `build-shared/multiarch-tuning-operator/admin_01-operator.yaml:23-35`; `core-services/README.md:33-37` describes the same automation for core-services | An operator is possible, but installing it is a release-repo change owned by the build-farm owners (§13.2, §13.8) |
| Credentials arrive as a **vault mount** | the CI step's `credentials:` stanza: `collection: vsphere`, `group: ibmcloud/ci`, `mount_path: /var/run/vault/vsphere-ibmcloud-ci` | Secrets are files, not env vars |
| The vCenter slice is **leased**, and the lease is the real lifecycle | `CLUSTER_PROFILE_NAME=vsphere-elastic`, `$SHARED_DIR/LEASE_single.json` → `GOVC_URL/CLUSTER/DATACENTER/DATASTORE/NETWORK`, `vcpus`, `memory` | The job creates and destroys inside a leased scope. Lease expiry is the **outer** bound on a leak, measured in hours; §5.7's sweep exists because that bound is too slow to be a teardown strategy |

Two in-repo precedents were examined as possible patterns to copy, and both were rejected:

- **Terraform + state tarball** — `ci-operator/step-registry/quay/provisioning-storage-s3/*-commands.sh`
  writes `.tf` files to a temp dir, applies, then `tar -cvzf terraform.tgz` into `$SHARED_DIR`; the
  separate `quay/deprovision` step untars and destroys. It works, and it is exactly the fragility to
  avoid: if the create step dies before line 103, destroy has nothing to work with, and the 1 MiB
  Secret budget is shared with kubeconfig and every other step's files.
- **Pulumi** — `redhat-developer/rhdh/*/mapt/*` mention Pulumi; a Pulumi run inside a Prow pod is
  possible, but requires a remote (S3) backend or a state tarball in `$SHARED_DIR`, and gains
  nothing here: there is no `preview` value in a job that must converge one leased vCenter, and
  `pulumi destroy` needs the same tarball the Terraform pattern needs.

---

## 3. Options considered

| Option | Runs in a Prow step | No controller | Reproducible | Teardown | Verdict |
|---|---|---|---|---|---|
| **Go CLI over govmomi, ensure-by-name** | yes | yes | pinned Go modules, single binary | delete by name; nothing to leak | **Selected** — the core package |
| Terraform / OpenTofu | yes (precedent) | yes | yes | state tarball in `$SHARED_DIR` | Rejected: DSL, state plumbing, 1 MiB budget; buys nothing |
| Pulumi (+ `pulumi-command`) | yes (precedent) | yes | yes | remote backend or tarball | Rejected: state without state's benefits; program-level side effects are preview-unsafe |
| `NestedEnvironment` operator on the build farm | yes — writes a CR, waits on status | no (controller) | pinned image, mirrored | finalizer + GC | **Selected** as the CI front end (§13); the operator runs the same core package |
| Pulumi Kubernetes Operator | yes (as a CR) | no | n/a | reconcile loop | Rejected: Pulumi's program model, no better than §13's controller, and it needs the same operator install |
| CAPV / actuator-pkg as a controller | no | no | n/a | reconcile loop | Rejected: no fabric operations, and it wants a management cluster |
| `vm-operator` | yes | yes | yes | CR-driven | Rejected: no fabric operations (DC/cluster/DVS/datastores/hosts) and boot-disk-only resize, which blocks the nested ESXi data disk |

---

## 4. Decision

Build **one controller** that talks to the hosting vCenter over govmomi, performs the 18 tasks as
ordered, cancellable Go code inside reconcile loops, and **keeps no state file** — desired state is the
`NestedEnvironment` object, and every object it creates is findable by name.

There is one surface and one binary: `cmd/main.go`, a controller-runtime manager. CI's only job is to
create the object and wait. That choice is what removes the per-change step image — the step's script is
mounted from `openshift/release` (`run_as_script: true`) and runs nothing but `oc`.

Three properties make this a strict improvement:

1. **Ownership by name replaces state.** Every object the provisioner creates has a name derived
   from `CLUSTER_NAME` (§5.3), so a later run can find them without having witnessed the create.
   `up` is therefore idempotent and re-runnable after a partial failure; `down` needs no state file
   and works even if `up` never finished.
2. **Concurrency is free.** Hosts are independent; `errgroup` with a bounded limit turns N×T into
   ~T. This is the largest wall-clock win available, and only reachable because phases are Go code.
3. **The implicit knowledge becomes testable.** Waits become typed polls with budgets; the NIC
   workaround becomes a function with a comment and a test; vcsim gives a local fixture.

---

## 5. Architecture

### 5.1 The one surface: a CR

There is no CLI. The provisioner is a controller; the only way to ask for an environment is to create
an object, and the only way to remove it is to delete that object.

```
apiVersion: nested.openshift.io/v1alpha1
kind: NestedEnvironment
```

The API, conditions and status contract are §13.3–§13.4. The CI step (§7) creates the object from the
inputs it already has, waits for `Ready`, and copies three values out of `.status` into `$SHARED_DIR`.

Everything the old CLI verbs did lives on the object:

| Old verb | Now |
|---|---|
| `up` | create/reconcile `NestedEnvironment`; progress via `.status.conditions`, per object in `.status.objects[]` |
| `status` | `oc get nestedenv -o yaml` — `.status` *is* the status output |
| `verify` | the `Ready` condition is the verification; it is only `True` when hosts are connected, the cluster has its hosts, the datastore is visible and the vCenter API answers |
| `down` | `oc delete nestedenv` — the finalizer deletes in reverse dependency order |
| `down --stale` | the controller's own GC pass over owner-labelled objects whose lease has expired |

There is deliberately no `--dry-run`: a controller's equivalent is reading `.status` before the first
reconcile mutates anything, and adding a preview mode would be a second code path to keep true.

### 5.2 Package layout

```
cmd/main.go                     the manager: builds the phase list, owns the connection cache
api/v1alpha1/                   NestedEnvironment types, conditions, deepcopy, CRD
internal/controller/            the reconciler: phase loop, conditions, finalizer, timeout
internal/platform/              spec -> typed topology; semantic validation
internal/vsphere/               connection, session cache, lease/Secret resolution, TLS, CA cert
internal/vsphere/ensure/        idempotent Ensure*/Delete* per vSphere object
internal/vsphere/vm/            clone, OVF deploy, disks, power, guest address
internal/phase/preflight/       the inputs proven reachable: OVAs, vCenter, lease placement
internal/phase/vms/             the nested ESXi hosts, in parallel
internal/phase/vcenter/         the appliance: OVF with vApp properties, API, CA certificate
internal/phase/fabric/          the nested vCenter's own configuration, in dependency order
internal/deploy/                tests for deploy.yaml (pinned image, namespaced RBAC)
config/                         generated CRD, RBAC, kustomize
```

The `internal/` boundary is deliberate: nothing here is a public library yet. If the ensure helpers
prove generally useful, they can be lifted into an exported package later without a design change.

Each phase has the same shape, so the reconciler is a list rather than a switch:

```go
type Phase interface {
	Name() string
	// Reconcile converges as much as it can without blocking, and reports whether
	// it is done, what it observed, and when to look again.
	Reconcile(ctx context.Context, env *v1alpha1.NestedEnvironment, top *platform.Topology) (Result, error)
	// Delete removes what the phase created. It must be idempotent: teardown is
	// retried after a blocked pass.
	Delete(ctx context.Context, env *v1alpha1.NestedEnvironment, scope *DeleteScope) error
}

type Result struct {
	Done         bool
	RequeueAfter time.Duration
	Objects      []v1alpha1.ObservedObject
	VCenter      *v1alpha1.ObservedVCenter // only the vcenter phase sets this
}
```

`Result` is the only channel from a phase to status: a phase never writes `.status` itself, because the
controller merges Results and would prune anything written behind its back.

### 5.3 Ownership and naming (the replacement for state)

Names are computed, never recorded:

| Object | Name | Source |
|---|---|---|
| folder for nested VMs | `nested` (or `$GOVC_FOLDER`) | `group_vars/all.yml:vc_folder` |
| vCenter VM | `<CLUSTER_NAME>-1` / `<NAMESPACE>-vcenter` | `vcnested.yml:30`, `run-from-job.sh` |
| ESXi VM *i* | `<CLUSTER_NAME>-<i>` (`i` from 1) | `main.yml:78-80`, `esxinested.yml:10-11` |
| datacenter *n* | `cidatacenter-nested-<n>` | `platform.yaml`, `zones-commands.py` |
| cluster *n* | `cicluster-nested-<n>` | same |
| dvSwitch | `dvSwitch-nested-<datacenter>` | `dvs_hosts_vcenter.yml:18-30` |
| portgroup | `$GOVC_NETWORK` | `group_vars/all.yml:vc_fact_deployment_network` |
| resource pool | `ipi-ci-clusters` | `addhosts_vcenter.yml:205-212` |
| VMFS datastore | `Datastore-<host-ip>` | `create_datastore.yml:37-58` |
| tags | zone/region per failure domain | `tagging.yml:18-90` |
| DRS host group | `<zone>` with `zoneAffinity: HostGroup` | `host_groups.yml:12-40` |

Two consequences to state explicitly in the code:

- **Ownership is scoped by name and label.** Teardown must never delete an object that does not carry
  this environment's `nested.openshift.io/owner` label, and must never delete a leased object
  (`datacenter`, `computeCluster`, `datastore`, `networks` from the `Lease`) — those belong to the
  lease, not to us.
- **A collision is an error, not an adoption.** If `<CLUSTER_NAME>-1` exists but was not created
  with our OVF (detectable by label `nested.openshift.io/owner=<CLUSTER_NAME>` written at create
  time), stop and report. CI naming includes `NAMESPACE` + `UNIQUE_HASH`, so collisions indicate a
  real bug.
- **Under the controller (§13) the same rule is enforced twice.** The name is still the lookup key,
  but ownership is also written as a `nested.openshift.io/owner=<CLUSTER_NAME>` label and bound by a
  finalizer, because the CR — not an exiting process — drives deletion. The CR records *desired*
  state only; it is not a state file.

### 5.4 Reconcile semantics

Every `Ensure*` function obeys the same contract:

```
ensure(ctx, spec) (created bool, err error)
  1. look up by name
  2. not found  -> create, annotate owner, return created=true
  3. found      -> compare the fields we own (see below); correct drift if mutable, error if not
  4. return created=false
```

Drift is checked only for fields the provisioner owns — never for fields vSphere manages (MoIDs,
runtime state, host UUIDs). Concretely: cluster → `drsAutomationLevel`, HA flags + advanced settings;
host → membership in the cluster; DVS → MTU, version, uplink count, portgroup VLAN/ports/binding;
datastore → existence and access mode; VM → memory, CPUs, cores-per-socket, nested-HV, disk sizes,
NIC backing and connected state.

The one owned field that cannot be corrected on a running VM is its hardware version. It is not a
Reconfigure field at all: vCenter accepts `config.version` in the spec, runs the task to success and
leaves the version alone, so it is applied through `UpgradeVM` — which needs the VM powered off, and a
nested ESXi is only ever powered off between its deploy and its first boot. The version is not pinned
to a constant either: the target cluster is asked what version it would use by default, which is the
highest its hosting ESXi hosts and vCenter support.

Before the first mutation, the reconciler logs the plan it is about to apply — the same listing a
`--dry-run` would have printed. There is no separate dry-run path: the plan is the first reconcile's
log lines, and `.status.objects[]` is its machine-readable form.

```
would create  vcenter   ns-vcenter        (4 vCPU, 19 GB, tiny, dhcp)
would create  esxi      cluster-1-1       (6 vCPU, 24 GB, nested-HV, 2 NICs, +1024 GB disk)
exists        cluster   cicluster-nested-0
drift         dvs       dvSwitch-nested-cidatacenter-nested-0   mtu 1500 -> 9000
```

### 5.5 Concurrency

```go
g, gctx := errgroup.WithContext(ctx)
g.SetLimit(hostsThisPass)            // controller-wide cap, not a flag — see the note below
for _, host := range hosts {
    g.Go(func() error { return vms.ReconcileHost(gctx, host) })
}
```

The cap is the manager's `MaxConcurrentReconciles`, plus a **per-vCenter semaphore** so fifteen CRs
against one leased vCenter do not open fifteen clones at once (§14.2). Ordering is expressed by
statement position, not a state graph: ESXi hosts run in parallel, VCSA runs after them (it needs
nothing from them, but the hosting cluster capacity does), fabric phases are sequential because they
mutate shared vCenter objects.

### 5.6 Waits and guest interaction

| Wait | Implementation | Budget |
|---|---|---|
| VM powered on | `object.Task.WaitForResult` on `PowerOnVM_Task` | run context |
| Guest IP | `mo.VirtualMachine.WaitForIP` (govmomi) | 20 min |
| Tools running | `property.Wait` on `guest.toolsRunningStatus` | 20 min |
| ESXi accepting API | `net.DialTimeout` tcp/443, `wait.PollUntilContextTimeout` | 15 min |
| vCenter API answering | `govmomi` `About` call with backoff | 30 min |

All of these are the same three primitives (poll, dial, task-wait) with different predicates, which
is the point: one implementation, one cancellation path, structured errors that say which host and
which wait failed.

**The budgets are per object, not per run.** A reconcile that returns `RequeueAfter` has no run context
to carry a 20-minute budget, so each budget is a *deadline stamped on the status entry* of the object
the wait belongs to, and the condition reason names the wait that is running. The one
whole-environment budget is `spec.timeoutSeconds` (§13.3), which the step's `oc wait --timeout` is
always longer than (§14.4).

In-guest work (certificate installation, currently `getcerts.yml` with `get_url` + SSH) uses
`guest.StartProgramInGuest` via the Tools channel that is already up. No SSH keys, no
a separate credential path, and no SSH.

### 5.7 Failure semantics

- **Conditions, not exit codes.** `Progressing`, `Ready`, `Degraded` (with `reason` and a
  message naming the vSphere object) are the interface. A CI step maps `Failed` to its own non-zero
  exit; the controller never decides a job's exit code.
- **Partial failure is a condition, not a cleanup routine.** A half-created environment stays as it is and
  is retried on the next reconcile; the failed phase's condition says which object stopped it and what
  the object looked like. Deleting the CR then deletes whatever the owner label says was created,
  whether or not the first reconcile ever finished — the finalizer replaces both "re-run `up`" and
  "roll back what this run did".
- **Leaks:** the controller's GC pass deletes objects that carry our owner label whose
  `NestedEnvironment` no longer exists **and** whose recorded `nested.openshift.io/job-namespace` is
  gone. It runs on a timer, so a leaked environment is found in minutes, not at lease expiry (the bounds
  relationship is §2's lease row). It reads no lease. A VM that does not record its job namespace is
  never swept.
- **Logs:** per-object structured logs to the controller's stdout; a failed reconcile emits
  `oc describe nestedenv` plus events into `ARTIFACT_DIR` from the step, because the job log only sees
  the wait.

---

## 6. Code reuse

Principle: **copy behaviour, not dependency trees.** Both upstream repositories are Apache-2.0;
copied files keep their headers, and the repository will carry a `NOTICE` listing what was derived.
Importing whole packages was evaluated and rejected for the reasons in §6.3.

### 6.1 `cluster-api-provider-vsphere`

| Upstream | What it gives us | Use |
|---|---|---|
| `pkg/session/session.go` | session construction/keepalive for vim25 | copy — the session lifecycle is exactly what we need, without CAPI types |
| `pkg/services/govmomi/service.go`, `util.go`, `errors.go` | task result handling, error classification, retry helpers | copy the task/error helpers |
| `pkg/services/govmomi/vcenter/clone.go` | clone specification assembly | adapt for OVF/template deploy |
| `pkg/services/govmomi/template/template.go` | template lookup + hardware extraction | reuse as-is |
| `pkg/services/govmomi/find/object.go` | inventory path resolution (datacenter/cluster/pool/folder/datastore/network) | reuse — this is the tedious part of every ensure function |
| `pkg/services/govmomi/net/net.go` | NIC discovery/matching by MAC/backing | reuse for the "patch NICs after clone" step |
| `pkg/services/govmomi/power/power.go` | power state transitions | reuse |
| `pkg/services/govmomi/cluster/{service,rule,vmgroup}.go` | cluster configuration (DRS/HA), rule and group creation | adapt — DRS/HA and host groups are phase 3 |
| `pkg/services/govmomi/clustermodules/` | cluster modules | not needed; skip |
| `pkg/services/govmomi/ipam/` | IP claim handling | optional; our guests are DHCP (see §11 R1) |
| `pkg/services/vmoperator/` | CAPV's integration with vm-operator's API | reference only — shows how a second consumer talks to `vm-operator` objects, relevant if we later add a vm-operator mode |
| `pkg/util/` (`fetch_object`, `ipfamily`, `label`) | small helpers | copy selectively |

Not reused: `pkg/util`, controllers, webhooks, anything requiring `sigs.k8s.io/cluster-api` types.

### 6.2 `vm-operator`

| Upstream | What it gives us | Use |
|---|---|---|
| `pkg/util/vsphere/client/client.go` | one place that builds vim25 + REST clients with userinfo, keepalive and re-login on session expiry | copy — this is the client we want, minus config coupling |
| `pkg/providers/vsphere/session/` | session/patch flow driven from a VM object | reference |
| `pkg/providers/vsphere/vmlifecycle/create_contentlibrary.go` | OVF deploy and clone from a Content Library item, including the ConfigSpec-to-XML handoff | adapt: we deploy from a library item too, so the deploy call shape is reusable |
| `pkg/providers/vsphere/vmlifecycle/create_clone.go` | clone spec, boot-disk resize | adapt; extend to non-boot disk resize, which `vm-operator` does not do (§3) |
| `pkg/providers/vsphere/vmlifecycle/bootstrap_vappconfig.go` | vApp/OVF property encoding | reuse — this is how `guestinfo.cis.*` and `DeploymentOption.value` get set |
| `pkg/providers/vsphere/virtualmachine/{devices,cdrom,storage}.go` | device edits (NICs, disks, CD-ROM), provisioning type mapping | adapt |
| `pkg/providers/vsphere/network/{network,devices}.go` | portgroup resolution and eth-card matching | adapt for the named-provider path |
| `pkg/providers/vsphere/placement/` | DRS/zone placement | not needed |
| `hack/vcresearch/nic-unit-numbers/main.go` | a standalone, dependency-light govmomi program (Content Library + vApp + device layout) | use as the structural template for `hack/` experiments |

### 6.3 Why copy rather than import

- `sigs.k8s.io/cluster-api-provider-vsphere` and `github.com/vmware-tanzu/vm-operator` both pull in
  `controller-runtime`, the CAPI API, and their own CRD types. Importing a leaf helper drags that
  whole graph into a binary that needs exactly one thing: a vCenter connection.
- Both packages' entry points take their own API types (`VSphereVM`, `vmopv1.VirtualMachine`) as
  inputs. Adapting them would mean constructing fake CRs — more code than the function we wanted.
- Copying keeps the binary small and `go mod verify`-able, and makes divergence explicit. Where a
  copied function is modified, the header comment records the upstream path and the reason.

Revisit if a stable, dependency-light helper package appears upstream (e.g. a `govmomi-utils`
module); then a single import replaces the copies.

### 6.4 Reuse under the operator front end (§13)

An operator adds **no reuse** from these two repositories: the only operator-shaped code either one
has is controller-runtime wiring around its own CRDs, and controller-runtime is upstream
Kubernetes, not theirs. The reuse list is identical for the CLI and the controller, which is the
whole argument for one core with two front ends.

What is worth taking, checked file by file:

| Upstream | What it gives us | Verdict |
|---|---|---|
| `vm-operator/pkg/util/vsphere/client/client.go` | vim25 + REST client, keepalive, session re-login, PBM; imports govmomi and `pkg/log` only | **copy** — smallest useful win, and it deletes our session code |
| `vm-operator/pkg/providers/vsphere/network/gosc.go` | **not what it looks like**: it maps a guest-OS *customization* spec (`GuestOSCustomization`), and its `Bootstrap` input (`network/bootstrap.go:14-27`) imports corev1, net-operator, nsx and `vmopv1` types | **not copyable** — taking it drags four CRD API groups for a function unrelated to guest ops. Guest operations come from govmomi directly. |
| `vm-operator/pkg/providers/vsphere/network/{devices,list_interfaces,external}.go` | DVS portgroup backing, interface listing | **reference only** — each imports `vmopv1`, `netopv1alpha1`, `vpcv1alpha1`, `ncpv1alpha1` and `pkgctx.VirtualMachineContext` (devices.go:21-32, list_interfaces.go:12-23, external.go:13-23). Rewriting against govmomi is less work than unwinding that. |
| `vm-operator/pkg/providers/vsphere/vmlifecycle/update_status.go:897-913` | `MarkVMToolsRunningStatusCondition` — the tools-running state machine, and nothing more; the guest-IP condition is not in that range | **copy the logic**, not the file: the signature takes `*vmopv1.VirtualMachine` |
| `vsphere-capacity-manager-vcenter-ctrl/internal/controller/lease_controller.go:86-145` (delete path), whole `Reconcile` spans 79-210 | lease-delete cleanup by `cluster-id` label (managed entities, children, tags), plus a leak sweep on fulfill and per-lease vim25 clients | **reuse the design** — this is the closest existing implementation of lease-scoped GC, and it means §13.1's leak collection is not new work |
| `vm-operator/pkg/providers/vsphere/session/session_vm_update.go` | session → patch flow from a VM object | **reference** |
| `vm-operator/pkg/providers/vsphere/virtualmachine/{configspec,devices}.go` | building ConfigSpecs: device edits, extraconfig, hardware version | **reference** — useful for the NIC-type patch and `vvtdEnabled`, but coupled to their VM type |
| `cluster-api-provider-vsphere/pkg/services/govmomi/vcenter/clone.go`, `create.go` | clone with device changes, disk resize | **reference** — our VMs come from an OVA, not a template clone; the device-change code still applies |
| `cluster-api-provider-vsphere/pkg/services/govmomi/{power,find,net}/` | power ops, finder helpers, network specs | **copy selectively** |
| `cluster-api-provider-vsphere/pkg/services/govmomi/util.go` | in-flight task reconcile, task retry (`reconcileInFlightTask`, `checkAndRetryTask`) | **reference only** — takes `capvcontext.VMContext` |

What **neither** repository has, and therefore has to be written against govmomi directly — this is
the part of the job that is genuinely ours:

| Missing everywhere | Where it shows up |
|---|---|
| datacenter, cluster, standalone-host add, DVS, portgroup, VMFS datastore creation | `grep CreateDatacenter\|AddStandaloneHost\|CreateDVS\|CreateDatastore` returns **zero** hits in both repos |
| OVF import **with OVF property injection** (`esxiova`, `vcenterova`, `httpova`) | vm-operator only does content-library and Fast Deploy OVF (`vmprovider.go:303-311`); CAPV has none |
| nested-HV enablement | one extraConfig flag; vm-operator exposes it in its API (`virtualmachine_compute_types.go:166-170`) but the code is trivial |
| host-side ordering: HBA rescan, maintenance-mode exit, host add, datastore on host | there is no upstream to copy from; the vSphere API sequence is the reference |

The honest split, after checking each file: **one** thing is cleanly copyable (`pkg/util/vsphere/client`,
which imports govmomi and `pkg/log` only). Everything else in `vm-operator`'s vSphere packages is coupled
to `vmopv1` or to the net/nsx API groups, and `vsphere-capacity-manager-vcenter-ctrl` is more valuable
as a *design* reference for lease-scoped GC than as code. The fabric half plus OVF-with-properties has
no upstream and is the bulk of the work.

---

## 7. Prow integration

The step contract does not change, so no consumer needs editing.

**Image.** Nothing new is needed on the step side. Today `ci/nested-environment-builder` is a **mirror**
of `quay.io/ocp-splat/nested-environment-builder:latest` (`core-services/image-mirroring/_config.yaml:364-365`),
published from its own repository's build workflow,
and pinned by consumers via `base_images`. After the change the step runs `oc` and `jq` and nothing else, so it can move to
`from: upi-installer` — the image the lease step already uses — so no image has to be built for it.

The controller's image is separate and is not a CI image (§13.2): built and pushed to quay by
`.github/workflows/ci.yml`, pulled by the Deployment on `vsphere02` with `imagePullPolicy: Always`.

**Refs** (unchanged names, new commands):

| Ref | Today | After |
|---|---|---|
| `ipi-conf-vsphere-nested` | `run_as_script: true` with a `commands:` script running the legacy provisioner | `commands: …-commands.sh` with `from: upi-installer` — heredoc → `oc create -f -` into `vsphere-infra-helpers`, `oc wait --for=condition=Ready`, then write `install-config.yaml`/`nested-inventory.json` from `.status` (§13.5) |
| `ipi-conf-vsphere-nested-zones` | shim writing the platform file | **unchanged** |
| `ipi-conf-vsphere-nested-host-groups` | shim writing the platform file | **unchanged** |

**Chains and workflows** — also unchanged: `ipi-conf-vsphere-nested-{zones,host-groups}-chain`,
`cucushift-installer-rehearse-vsphere-ipi-nested-{zones,host-groups}-provision`,
`openshift-e2e-vsphere-nested-workflow`, `openshift-e2e-vsphere-host-groups-workflow`.

**Input contract (must match byte-for-byte):**

| Input | Source |
|---|---|
| `SHARED_DIR/<platform file>` | written by the zones/host-groups shim |
| `SHARED_DIR/LEASE_single.json` | lease step, **for placement only**: `status.server`, `status.topology.*` — datacenter, cluster, datastore, networks. The lease's `spec.vcpus`/`spec.memory` are not read: the CR sizes the hosts (§13.3) |
| `GOVC_URL/USERNAME/PASSWORD/DATACENTER/DATASTORE/CLUSTER/NETWORK` | lease-derived env, as today |
| `CLUSTER_NAME`, `NAMESPACE`, `NESTED_PASSWORD` | step env |
| `VCENTER_VERSION` (7/8), `NESTED_DATACENTERS`, `NESTED_CLUSTERS`, `USING_NESTED_SHARED_DATASTORE` | step env |
| host names, CPU, memory and disk size | **the CR**: `spec.hosts[]` names the hosts and assigns their failure domains, `spec.sizing` (overridable per host) sizes them. The legacy `HOSTS`, `HOSTS_PER_FAILURE_DOMAIN`, `VCPUS`, `MEMORY` and `DISKGB` env no longer exist |
| vault mount `/var/run/vault/vsphere-ibmcloud-ci` | step credentials |

**Output contract:**

| Output | Consumer |
|---|---|
| `SHARED_DIR/install-config.yaml` rewritten to the nested vCenter | `ipi-install-vsphere` |
| `SHARED_DIR/nested-inventory.json` | downstream QE/nested steps |
| `SHARED_DIR/vips.txt` (if used) | installer |
| `$ARTIFACT_DIR/**` | humans, `gather` |

**Size discipline:** everything written to `SHARED_DIR` must stay well under the 1 MiB Secret
budget (§2). The inventory file is written minified with a documented cap; logs go to
`ARTIFACT_DIR`, never `SHARED_DIR`. The `NestedEnvironment` `.status` is the exception — small by
construction (§13.3) — and the step copies only the three values it needs into `SHARED_DIR`.

---

## 8. Teardown

Reverse dependency order, by name, with owner-annotation checks:

```
delete VCSA and ESXi VMs (power off, then destroy; unregister on failure)
delete DRS host groups, tags/categories
delete the DVS and its portgroups
delete VMFS datastores we created; unmount NFS shares
remove hosts from vCenter
delete nested clusters, then nested datacenters
release the lease (handled by the framework, not by us)
```

Two safety rules, both enforced in code: never delete an object from the lease, and never delete an
object whose `nested.openshift.io/owner` label does not match this environment.

If a vCenter is unresponsive during teardown, the finalizer deletes the VMs via the *hosting* vCenter
(which is what actually reclaims the resources) and leaves the unreachable fabric objects to the GC
sweep, recording what it could not reach. This is the case `vsphere_remove.yml` handles today, and it
is why the sweep is name-based rather than state-based. It is also bounded: after the finalizer
deadline the environment releases the object and hands the remainder to the sweep, so a dead vCenter
cannot wedge a `ci-op-*` namespace (§14.5).

---

## 9. Testing

1. **Unit** — pure functions: spec validation, name derivation, condition transitions, lease-scope
   validation, status serialisation. No network.
2. **envtest + vcsim, in one process** — envtest gives the API server and etcd the reconciler needs;
   vcsim gives the vCenter. A test creates a `NestedEnvironment`, runs the reconciler, and asserts the
   conditions and `status.objects[]`. Verified vcsim capability matrix (`/Users/jcallen/Development/govmomi`):

   | Parity object | vcsim | Evidence |
   |---|---|---|
   | datacenter, cluster, standalone-host add | **yes** | `simulator/folder.go` (`CreateDatacenter`, `CreateClusterEx`, `AddStandaloneHostTask`) |
   | OVF import **with vApp property mapping** | **yes** | `simulator/ovf_manager.go:139-153,345` (`CreateImportSpec` honours `PropertyMapping`), `simulator/resource_pool.go` (`ImportVApp`) |
   | template clone + device changes | **yes** | `simulator/virtual_machine.go:2991` (`CloneVMTask`) |
   | VMFS datastore creation | **no** | `simulator/host_datastore_system.go` has `CreateLocalDatastore`, `CreateNasDatastore` and vSAN only |
   | vAPI tags | **no** | vcsim serves no REST vAPI at all |
   | DVS creation **and** DV portgroups | **yes** | `simulator/folder.go` (`CreateDVSTask`, covered by `folder_test.go:571`), `simulator/dvs.go:45` (`AddDVPortgroupTask`). Note: `DistributedVirtualSwitchManager.CreateDVS_Task` has no handler, only the folder path |
   | HBA rescan (`RescanAllHba` + `RefreshStorageSystem`) | **yes** | `simulator/host_storage_system.go:34,52`; the first swaps in an inventory containing Fibre Channel HBAs, so the effect is observable through `config.storageDevice.hostBusAdapter` |
   | host power policy, host auto-start defaults | **no** | the ESX fixture advertises `configManager.powerSystem` and `configManager.autoStartManager`, but neither object is in the vcsim registry (any read faults "already been deleted or has not been completely created") and there are no `ConfigurePowerPolicy`/`ReconfigureAutostart` handlers |
   | guest Tools / guest IP | simulated, not real | no guest OS runs; treat `WaitReady` as fixture-driven |

   So the VM path (M1, M2) *is* simulatable, including OVF properties, and so are host add and the
   distributed switch. The two rows vcsim cannot cover — VMFS datastore creation and vAPI tags — are
   written against narrow interfaces (`VMFSCreator`, `TagAPI`) so their naming, device selection and
   idempotency logic is unit-tested with a fake, and only the thin real adapter needs the leased run.
   The simulator is deliberately **not** patched to fabricate those: a handler that returns success
   without the semantics would let a broken implementation pass its tests. `govmomi/govc/test` and `vm-operator`'s vcsim builder are the models.
3. **Leased integration** — the only place the fabric rows run for real: create a `NestedEnvironment`
   against a developer's leased vCenter, watch it reach `Ready`, `oc delete` it. Manual, opt-in,
   documented in `docs/developing.md`.
4. **Prow rehearsal** — the real acceptance test: the existing rehearsal jobs
   (`cucushift-installer-rehearse-vsphere-ipi-nested-zones-provision` and the host-groups variant)
   against a `ci-operator` config pointing at the patched step ref. Parity means those jobs pass
   unchanged.
5. **Parity matrix** — Appendix A is executed as a checklist against every rehearsal run, including
   the fields that are easy to lose in a rewrite (hw version 21, cpu/mem shares high, nested-HV,
   disk unit 2, DVS MTU 9000, HA advanced settings).

---

## 10. Milestones

| # | Milestone | Exit criteria |
|---|---|---|
| M0 | Operator skeleton: `api/v1alpha1` types, CRD, manager, reconciler with one no-op phase and the finalizer | `kubectl apply` a `NestedEnvironment` on `vsphere02`; it reaches `Ready` without touching vSphere; `oc delete` returns it to gone; envtest test covers both |
| M1 | Media + ESXi VMs (parallel phases) | N ESXi VMs deployed from the OVA, nested-HV, 2 NICs, data disk resized; guest IP and 443 observed as conditions |
| M2 | VCSA OVA + vApp properties | vCenter API reachable from inside the reconcile; `DeploymentOption.value` and `guestinfo.cis.*` set |
| M3 | Fabric: DC, cluster, DRS/HA, hosts, datastores, DVS, tags, host groups, RP | `Ready` only when the nested vCenter matches the behaviour checklist object-for-object (Appendix A) |
| M4 | Certs via guest ops | certs installed without SSH; CA PEM in `.status.vcenter.caCert` |
| M5 | Teardown + GC sweep | `oc delete` removes everything in reverse order; the sweep reclaims a deliberately abandoned environment. Verified live: three VMs planted in the hosting datacenter — one whose lease was gone (destroyed), one naming a live lease (survived), one with no lease annotation (survived, "lease is unknown") — and the live environment skipped every pass. The lease gate those three exercised was replaced by the job-namespace gate (§14.6) when the operator was decoupled from the lease; the equivalent live verification is now "namespace gone → destroyed, namespace present → survives, no annotation → survives" |
| M6 | CI cutover | rehearsal jobs green with the patched step ref; the legacy provisioner retired |

M1 is the first milestone worth reviewing in code: it forces the session, the wait primitives, the
OVF path and the NIC quirk into their final shape, and it is where `RequeueAfter` either works or the
reconciler blocks.

---

## 11. Risks

| # | Risk | Mitigation |
|---|---|---|
| R1 | Guests are **DHCP** today (`guestinfo.cis.appliance.net.mode=dhcp`); a Go rewrite that assumes static IPs breaks the leased-network assumption | Keep DHCP; the `GuestIP` condition is only true once the guest reported an address, and `Ready` requires it. Do not add IPAM |
| R2 | Portgroup name may not be RFC 1123 safe (a bare `VM Network` breaks name derivation in the named-network path) | Validate at parse time and fail early with the offending name; document the constraint |
| R3 | Nested ESXi needs the **non-boot** disk resized to `DISKGB` (unit 2). `vm-operator` only handles the boot disk — copying its code without extending it silently produces hosts with no datastore | Explicit `ResizeDisk(unit=2)` in M1 exit criteria and a test |
| R4 | vcsim does not model OVF import or nested-hosting behaviour, so a green unit suite can hide a broken deploy | Fake at the `object.*` boundary for VM paths; treat leased integration + rehearsal as the real gate |
| R5 | Rewrite loses tacit behaviour (hw v21, shares, HA advanced settings, maintenance-mode exit) | Appendix A parity checklist executed per rehearsal run; the rehearsal inspects the objects directly, because `Ready` does not prove parity |

---

## 12. Open questions

1. **Upstream home.** `jcpowermac/nested-provisioner` → `openshift-eng/nested-provisioner`? Decides
   licensing (Apache-2.0) and the image build location in `openshift/release`.
2. **`getcerts` scope.** Does the cert step need to survive, or is it only required for a
   non-default vCenter certificate test path? If it stays, guest-ops is the implementation; if it
   can be dropped, M4 disappears.
3. **`vips.txt` and `nested-inventory.json` consumers** — enumerate them before changing shape.
   They are the least-documented part of the output contract.
4. **`USING_NESTED_SHARED_DATASTORE`** semantics are currently a flag passed into the legacy provisioner with
   no visible branch in the playbooks read for this design; confirm intent before encoding it.
5. **Do we keep a `govc` escape hatch in the image?** (Recommendation: yes, for debugging only,
   never in the code path.)
6. **Who owns the controller?** An operator on the build farm is a long-lived service that every
   vSphere CI job depends on: if it is down, nothing provisions; if it is buggy, it can delete
   another job's VMs. "Owns" therefore means *on call for it* — someone who answers when the nested
   provisioning breaks at 02:00 and decides whether to roll the image back. That should be the team
   that owns the leases and the nested environments (splat/vSphere CI), not the platform team that owns
   the build cluster, because they are the ones who can tell a controller bug from a vCenter bug.

7. **Does the API need an override escape hatch?** The legacy provisioner accepted an override file
   (`main.yml:14-21`), which let a job redefine any variable. Nothing in §13.3 replaces it. It only
   worked because it read files inside the pod; if it is still wanted it must be a `spec`
   field, and that is an API freeze — decide before M1.
8. **`vc_skip_tagging` is dropped silently.** Tagging is unconditional in Appendix A row 20, but the
   legacy provisioner gated it. Either carry the gate as `taggingPolicy:
   Always|Never` or state that it is gone and why.
9. **What does `nested-inventory.json` actually contain for its consumers?** The legacy provisioner dumped full
    `hostvars` (`main.yml:195-199`), including the vCenter password. We refuse to reproduce that, so
    enumerating the fields consumers read decides whether `status.objects[]` is sufficient or the step
    must write a richer artifact (overlaps §12.3).

Settled, not open: the controller's credential Secret is **written manually** (§13.3) — no Vault
Secrets Operator, no CSI projection. Vault stays the source of truth for the step's own mount; the
cluster-side Secret is a copy the owner updates when the password rotates, and the controller re-reads it.

---

## 13. Operator architecture — `NestedEnvironment` on the CI build farm

> This section is the architecture, not an alternative to one. There is no CLI: §5.1's surface is this
> object, and §5.4's `Ensure*` functions are already reconcile-shaped, so the controller is a reconciler
> over them rather than a second program.

### 13.1 The shape being proposed

```
today:  job → step pod → legacy provisioner (from an image) → vs

§13:    job → step pod → oc create NestedEnvironment → controller reconciles → oc wait → vs
```

One CR per nested environment. The CI step stops carrying provisioning logic: it builds the CR from
inputs it already has (lease + platform file), applies it into a **persistent namespace on the build
farm** (not the job's own namespace — §13.3 gives the evidence), waits for a condition, and copies
the results back into `$SHARED_DIR`. Teardown is an explicit `oc delete` from the down step plus a
finalizer.

What this buys, and nothing more:

- the CI-side contract becomes a manifest, so a behaviour change is a controller image instead of a
  step image;
- a failed reconcile is retried without waiting for the job to be staged and re-run — §5.7's recovery
  story, by contrast, needs something to re-run `up`;
- one status surface across every job, instead of an `ara` sqlite per run.

Drift repair (§5.4) and a lease-scoped sweep (§5.7) already exist in the predecessor designs, and the
closest working implementation of the sweep is `vsphere-capacity-manager-vcenter-ctrl`'s
`lease_controller.go:86-145` (`cluster-id`-labelled cleanup, plus a leak detection pass on fulfill). What the
ecosystem does not have is a controller that *provisions* the environment — that is the new part.

What it does not buy, stated plainly: the provisioning code still has to exist, still has to be built
into an image, and still needs that image rebuilt when it changes. The win is *where* it runs and
what happens when the job dies, not the absence of a binary.

### 13.2 Is it permitted? (this corrects §2)

| Question | Answer | Evidence |
|---|---|---|
| Does a step pod have API access to the build farm? | Yes — in-cluster SA credentials by default (opt-out `no_kubeconfig: true`), and it can write in its own namespace | `…/ipi/install/rbac/ipi-install-rbac-commands.sh:7-15`: `$KUBECONFIG` may point at the **cluster under test**, so the step `unset`s it and falls back to the pod's SA, then creates RoleBindings in `${NAMESPACE}` |
| Can a step write a **CR**? | **Unproven on the build farm.** The only precedent drives a controller on a *different* cluster | `…/ephemeral/namespace/reserve/ephemeral-namespace-reserve-commands.sh:44` — `oc login --token=$OC_LOGIN_TOKEN --server=$OC_LOGIN_SERVER` against the ephemeral OSCI cluster, token from a `credentials:` mount (`…-ref.yaml:5-8`). The `NamespaceReservation` CRD is **cluster-scoped** and the CR is created by `bonfire` (`:63-67`), not by the step |
| Can a step install a CRD? | No. The one step that tries is written to tolerate failure | `…/openshift-tests-extension/admission-crd-install/…-commands.sh:20-28` |
| Can a controller live on the build farm? | Yes. Two install styles exist on-farm: GitOps manifest (applied by per-cluster applyconfig periodics) and direct `oc apply` of a repo-owned `deploy.yaml` | GitOps: `build-shared/multiarch-tuning-operator/admin_01-operator.yaml:23-35`, `build-shared/ci-ns-ttl-controller/`. Direct: `vsphere-capacity-manager-vcenter-ctrl/deploy.yaml:31` (`image: quay.io/…`, `imagePullPolicy: Always`) applied with `make deploy IMG=…` (`README.md:32-36`) |

The old §2 row ("steps have no build-cluster API access") was wrong in one direction: a step *does*
talk to the build farm with its pod SA. What has no precedent is a step driving an **on-farm**
controller. The Ephemeral Namespace Operator — the obvious model — runs on the ephemeral cluster, not
on a build farm, and `clusters/build-clusters/build-shared/` carries no install manifest for it. The
on-farm install precedent is `multiarch-tuning-operator` alone.

**There is a precedent, and it is the `Lease` itself.** The vSphere jobs already request a namespaced
CR from a persistent controller, from a Prow step, today
(`ci-operator/step-registry/ipi/conf/vsphere/check/vcm/ipi-conf-vsphere-check-vcm-commands.sh`):

| What the lease step does | Line | What the nested step does |
|---|---|---|
| kubeconfig from a vault mount: `/var/run/vault/vsphere-ibmcloud-ci/vsphere-capacity-manager-kubeconfig`, overridable with `SA_KUBECONFIG` | `:472` | **identical** — the same mount, same variable name |
| namespace `vsphere-infra-helpers` | `:549`, `:643` | **identical** namespace |
| heredoc YAML piped to `oc create -f -`, name/labels make it idempotent | `:639-661` | same, one object instead of a list |
| polls `status.phase` in a jq loop | `:709` | `oc wait --for=condition=Ready` — our API has conditions, not a phase (§13.3) |
| teardown `oc delete leases… -l boskos-lease-group="${LEASED_RESOURCE}" -n vsphere-infra-helpers` | deprovision step `:16` | `oc delete nestedenv -l boskos-lease-group="${LEASED_RESOURCE}" -n vsphere-infra-helpers` |

So there is no new credential, no new namespace, no new auth mechanism and no build-farm RBAC change: the
nested step authenticates exactly like the lease step, to whichever cluster that kubeconfig already
points at, and the CR carries `boskos-lease-group` so teardown is a label delete like the lease's.
Options (a) build-farm `Role` grants and (b) a new scoped token are both unnecessary — this is the
simpler answer and it is the one §13.6 assumes.

The CR is still *not* placed in the job namespace (§13.3): `vsphere-infra-helpers` is persistent, which
is exactly why the lease pattern works.

**Deployment target.** The build cluster that runs the vSphere jobs (`vsphere02`), which is OpenShift
4.18 (Kubernetes 1.31) — so `apiextensions.k8s.io/v1` CRDs and a stock `apps/v1` Deployment, nothing
exotic.

**Licence: Apache-2.0.** Chosen because it is what upstreaming to `openshift-eng` requires and what
both reference projects use, so their patterns can be reused without reconciliation. The header lives
in `hack/boilerplate.go.txt`, which controller-gen stamps into generated files, so it is one place, not
fifty-six.

**Dependency policy, and one thing deliberately left out.** The manager does **not** wire
controller-runtime's metrics authn/authz filter (`pkg/metrics/filters`). That filter is what pulls
`k8s.io/apiserver` — and with it `google.golang.org/grpc` and the OpenTelemetry SDK — into the binary,
in order to protect a metrics endpoint this Deployment does not serve (`--metrics-bind-address`
defaults to `0`). Removing it deleted that entire dependency graph: nine reachable advisories went to
zero and the binary shrank by twelve megabytes. If metrics are ever exposed, add the filter back and
accept the graph; `govulncheck` runs in CI so the decision cannot quietly rot.

**The controller image is not a CI image**, and this removes the objection that produced this whole
section. `vsphere-capacity-manager-vcenter-ctrl` is the working precedent on the same cluster: image
built and pushed to quay (`make docker-build docker-push IMG=…`, `.github/workflows/ci.yml` for the
tests), deployed by `oc apply -f deploy.yaml` with a pinned `image:` and `imagePullPolicy: Always`.
No `openshift/release` image build, no `core-services/image-mirroring` entry, no consumer
`base_images` change — the mirror machinery exists for images that Prow *steps* run from, and this
one is pulled by a Deployment, not by a step. The step itself keeps an image it already has, because
all it runs is `oc`.

### 13.3 API

Written to `api-design` conventions (`+optional`/`+required` on every field, int32 + defaults, string
enums with `+kubebuilder:validation:Enum`, no booleans, no `phase`, `[]metav1.Condition` on a status
subresource, spec immutable). The shapes, not just the field names, are what `api_lint_types` will be
run against in M0.

# Type-level markers, which is where shortName and the printer columns live:
#   +kubebuilder:object:root=true
#   +kubebuilder:resource:path=nestedenvironments,scope=Namespaced,shortName=nestedenv
#   +kubebuilder:subresource:status
#   +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
#   +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.type=="Degraded")].reason`
#   +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

```yaml
apiVersion: nested.openshift.io/v1alpha1
kind: NestedEnvironment
metadata:
  namespace: vsphere-infra-helpers   # the persistent namespace the Lease already uses — NOT the job namespace
  name: <CLUSTER_NAME>
  labels:
    nested.openshift.io/owner: <CLUSTER_NAME>
    nested.openshift.io/job-namespace: <job ns>   # copied onto every VM the controller creates (§14.6)
    boskos-lease-group: <LEASED_RESOURCE>   # if the job holds one; the controller never reads it
spec:                                # +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable; delete and recreate"
  deploymentTarget:                  # +required, DeploymentTarget: the whole truth about placement
    server: <vcenter>                # +required: the hosting vCenter; also selects the credential keys
    datacenter: <datacenter>         # +required
    computeCluster: <cluster>        # +required
    datastore: <datastore>           # +required
    networks: [<portgroup>]          # +required, MinItems=1, +listType=atomic: order is the NIC order
  credentialsSecret: nested-vcenter  # LocalObjectReference, same namespace; keys "<server>.username", "<server>.password"
  lease:                             # +optional, LeaseReference{name, namespace}: PROVENANCE ONLY, read by nothing
    name: <lease>
    namespace: <lease ns>            # +optional: recorded as given; immutable
  media:                             # which vSphere build to deploy — resolved by the step, recorded here
    esxi:                            # the ESXi appliance OVF
      ovfURL: "http://<ova-host>/Nested_ESXi7.0u3q_Appliance_Template_v1.ova"
      version: "7.0u3q"              # +optional: for the ESXi<=vCenter check and for humans
    vcenter:                         # the vCenter appliance OVF
      ovfURL: "http://<ova-host>/VMware-vCenter-Server-Appliance-8.0.2.00100-22617221_OVF10.ova"
      version: "8.0u2c"
  sizing:                            # Sizing: the hardware every nested host gets unless it overrides it
    cpus: 8                          # int32, Minimum=1
    memoryMiB: 32768                 # int32, Minimum=2048
    diskGiB: 1024                    # int32, Minimum=20: the datastore step identifies the data disk by size
  hosts:                             # +required, MinItems=1, +listType=map +listMapKey=name
  - name: <CLUSTER_NAME>-1           # the VM name in the nested inventory; ownership is still the owner label
    failureDomain: zone-1
  - name: <CLUSTER_NAME>-2           # a host may override the shared sizing
    failureDomain: zone-2
    sizing:                          # +optional, *Sizing
      cpus: 16
      memoryMiB: 65536
      diskGiB: 512
  datastoreSharing: Shared           # Enum Shared|Dedicated; §12.4 semantics still open
  timeoutSeconds: 5400               # *int32, Minimum=60: the whole-environment deadline (§14.4)
  vcenter:                           # nested appliance options
    domain: vsphere.local            # the `domain` vApp property
    deploymentOption: tiny           # Enum tiny|small|medium|large|infrastructure
  failureDomains:                    # +listType=map +listMapKey=name
  - name: zone-1                     # placement inside the nested inventory, not a datacenter of its own
    datacenter: cidatacenter-nested-0
    cluster: cicluster-nested-0
    networks: ["VM Network"]         # []string, MinItems=1, +listType=atomic
  - name: zone-2                     # may share zone-1's datacenter and cluster
    datacenter: cidatacenter-nested-0
    cluster: cicluster-nested-0
    networks: ["VM Network"]
status:                              # +kubebuilder:subresource:status
  observedGeneration: 3
  lastSyncTime: "2026-01-01T00:00:00Z"
  conditions:                        # []metav1.Condition, +listType=map +listMapKey=type
  - type: Ready                      # Ready | Progressing | Degraded
    status: "True"
    reason: Provisioned              # Provisioned, Timeout, DeletingBlocked, or <phase>[/<check>]
    lastTransitionTime: "2026-01-01T00:00:00Z"
  topology: {datacenters: 2, clusters: 2, hosts: 2}   # observed totals; derived, never sent in spec
  objects:                           # +listType=map +listMapKey=kind +listMapKey=name
  - kind: VirtualMachine             # Enum VirtualMachine|HostSystem|Datacenter|Cluster|Datastore|Dvs|PortGroup|ResourcePool|HostGroup|Tag|DvsHostMember
    name: <CLUSTER_NAME>-1
    managedObjectID: vm-123          # allocated, from vSphere
    address: 10.0.0.5                # allocated; the per-host datastore is Datastore-<address>
    deadline: "2026-01-01T00:30:00Z"  # this object's wait deadline (§5.6)
    conditions:                      # per object: Created, PoweredOn, GuestIP, Tools, AddedAsHost
    - type: GuestIP                  # full metav1.Condition: message and lastTransitionTime are required
      status: "True"
      reason: GuestReportedAddress
      message: "guest reported 10.0.0.5"
      lastTransitionTime: "2026-01-01T00:12:00Z"
  vcenter:                           # singular: one nested vCenter per environment
    server: <deploymentTarget server>
    address: <nested vCenter IP>
    caCert: <PEM>
  leaseRef:                          # +optional, *LeaseReference: the lease this environment was handed
    name: <lease>                    # recorded so a human can trace it; nothing reads it back
    namespace: <lease ns>
```

What changed from the sketch, and why — each of these is frozen once a `v1` ships:

| Defect | Fix |
|---|---|
| `sharedDatastore: true` — booleans are forbidden in OpenShift APIs | `datastoreSharing` string enum |
| `status.objects[].phase` — `phase` is forbidden, and a scalar cannot say *which* wait is stuck | per-object `conditions []metav1.Condition` |
| no status subresource | `+kubebuilder:subresource:status`; without it the step's `oc apply` races the controller's status writes |
| no immutability | spec-root `XValidation: self == oldSelf` — editing `hosts` mid-flight would silently redefine teardown |
| hosts counted from a per-domain multiplier and sized from the `Lease`'s `vcpus`/`memory` | **`spec.sizing` plus `spec.hosts[]`**: the hosts and their hardware are what the job asks for, so they live in the CR, and two hosts in one domain can differ in size. **The CR is the truth about placement** — vCenter, datacenter, cluster, datastore, networks all live in `spec.deploymentTarget`. The `Lease`, when the job has one, is recorded provenance: written to `status.leaseRef` and read by nothing |
| `datacenters`, `clustersPerDatacenter` in spec | deleted: one datacenter and cluster per failure domain is derivable (§5.3); the counts are reported in `status.topology` |
| index-coupled `failureDomains: [names]` + `networks: [list]` | `failureDomains[]` objects keyed by `name`, each with its own networks |
| failure domains implicitly mapped one datacenter/cluster per index | **`failureDomain.datacenter` and `.cluster` are explicit**, because production specs point several failure domains at one datacenter and cluster (the host-groups shim writes both zones at `cidatacenter-nested-0`/`cicluster-nested-0`). Deriving one per index would invent `cidatacenter-nested-1`, an object nothing else expects |
| `leaseRef` / `credentialsSecretRef` | `lease` / `credentialsSecret` in the spec — the convention drops the `Ref` suffix. `status.leaseRef` keeps it, because a `Ref` is exactly what a pointer to a foreign object is |
| bare `int`, unvalidated version string | `*int32` + defaults |
| `vcenterVersion: "7"\|"8"` enum — a closed set, and one string indexes *both* OVAs | `spec.media` with explicit `esxi`/`vcenter` OVF references. A new vSphere build needs no controller change and no frozen enum; mixed pairs (ESXi ≤ vCenter) are expressible; the version→URL mapping stays in the release step, where `VCENTER_VERSION` already lives. The CR records exactly which OVA ran, which a ConfigMap reference would not |
| custom condition vocabulary (`Provisioning`, `WaitingForVCenterAPI`, `AuthFailed`) | `Ready` / `Progressing` / `Degraded`, with those words as `reason` values |
| `status.vcenters[]` list for a one-vCenter design; `deadline` with no spec counterpart | `status.vcenter` struct; `spec.timeoutSeconds` is the provisioning budget, `status.objects[].deadline` is per-object — not each other's counterpart. `status.leaseExpiry` is deleted: the operator no longer resolves a lease, so it cannot know an expiry, and the field was never written |
| `nested-provisioner/owner` label prefix | `nested.openshift.io/*` — the prefix must be the API group |
| no printer columns, no `NestedEnvironmentList`, no short name | `+kubebuilder:resource:shortName=nestedenv`, columns for `Ready`/`Reason`/`Age`, generated `List` |
| no FeatureGate for a new `v1alpha1` CRD | **not applicable here**: `+openshift:enable:FeatureGate` governs types that live in `openshift/api` and are compiled into the payload's CRD schema generator. This CRD is deployed by its own manifest in the release repo, so its gate is the manifest's presence, not a feature set |

Rules the API carries:

- **Not the job namespace.** The CR lives in the controller's persistent namespace. A `ci-op-<hash>`
  namespace is reaped by `ci-ns-ttl-controller` (`build-shared/ci-ns-ttl-controller/`) at soft 1 h /
  hard 12 h after the job's pods end, and namespace `Terminating` has no farm-side timeout — so a CR
  there would hand environment teardown to namespace GC, and a force-finalized namespace would leak the
  environment silently.
- **No credentials in the CR.** The controller reads `credentialsSecret`, shaped like
  cloud-provider-vSphere's: one Secret, keys `username` and `password`, named from configuration rather
  than mounted (`releases/v1.32/vsphere-cloud-controller-manager.yaml:14,43-44`). The Secret is
  **written by hand** — no VSO, no CSI projection — so an auth failure must surface `Degraded` with a
  reason naming the Secret: a stale copy after a password rotation has to be diagnosable from the CR.
  The step keeps its vault mount regardless, because `install-config.yaml` needs the same password.
- **`spec.lease` is provenance, and optional.** The controller does not read the `Lease` object: no
  placement, no credentials, no capacity, no gating, no teardown, and no RBAC on leases at all. When the
  field is set it is copied to `status.leaseRef` so a human can trace which lease was handed over. An
  environment with no lease is completely valid and provisions normally, which is what lets the operator
  run outside vsphere-capacity-manager.
- **`spec.deploymentTarget` is the whole truth about placement.** Every field is required, `networks` is
  `MinItems=1`, and nothing narrows it because there is nothing to narrow: the CR names the vCenter, the
  datacenter, the cluster, the datastore and the portgroups, and `vsphere.ResolveFor` builds the
  connection target from exactly those (`Target`), reading only the credential Secret. Preflight proves
  each object exists and reports a missing one by path (`preflight/DatacenterMissing`,
  `ClusterMissing`, `DatastoreMissing`, `NetworkMissing`).
- **Credentials are keyed by the target's server.** The Secret holds
  `"<server>.username"`/`"<server>.password"` per vCenter, where `<server>` is the spelling without
  scheme, userinfo or path (`vsphere.CredentialKey`); `spec.deploymentTarget.server` selects the pair.
  Any userinfo in the server spelling is stripped from the connection URL, because govmomi prefers URL
  credentials over `Username`/`Password` and would otherwise bypass the Secret.
- **The CR is desired state, not a state file.** `status.objects[]` is an *observation* log — what
  exists, its MoID, which wait it is in — never an ownership record. Deletion is driven by the owner
  label and the finalizer.
- **`status.vcenter.address` replaces `nested-inventory.json`** for the installer's `server` field, and
  **`status.vcenter.caCert` replaces `$SHARED_DIR/additional_ca_cert.pem`** — the one output the
  controller cannot write directly, because it has no `$SHARED_DIR`. The step materialises both. The
  rest of the old inventory (per-host IPs, host group map) is a §12 question, not a status field: the
  legacy inventory also carried the vCenter password, which must never be reproduced.
- **No `vips` in the CR.** `vips.txt` is written by an earlier step
  (`…/upi/conf/vsphere/vsphere-integration/upi-conf-vsphere-commands.sh:99-100`) and only read here;
  procurement does not own it.
- **Size.** `spec` + `status` stay in the kilobytes. The 1 MiB discipline from §2 now applies to etcd:
  no platform-file blobs, no per-reconcile history accumulated in conditions.

### 13.4 Reconcile contract (what changes against §5.4)

| §5.4 today | Under the controller |
|---|---|
| `ensure(ctx, spec) (created bool, err)` | `ensure(ctx, spec) (done bool, requeueAfter, err)` per object, with the per-object result folded into `status.objects[]` — one CR covers N hosts, N datastores, N portgroups, so a single `done` cannot say *which* host is stuck |
| 30×60s poll of the nested vCenter API (`vcnested.yml:130-140`) | `RequeueAfter` + `Progressing` with reason `WaitingForVCenterAPI`, deadline in `status.objects[]` |
| 900s TCP/443 wait (`esxinested.yml:132-138`) | same, one condition, exponential backoff |
| 10×30s guest-IP wait (`vcnested.yml:104-112`) | same, keyed on the VM's guest IP from vSphere |
| errors reported once, process exits | error → condition + bounded backoff; a pod restart resumes |
| `getcerts` writes `$SHARED_DIR/additional_ca_cert.pem` | `status.vcenter.caCert` |

What stays sequential, because it is genuinely ordered and not level-triggered: ESXi before VCSA;
host-add before datastore and before DVS attach; NIC patch after clone; `serial: 1` fabric mutation
(`main.yml:150`) and the HBA-rescan / maintenance-mode-exit steps (`addhosts_vcenter.yml:149-204`).
A reconcile loop is not a licence to drop ordering inside a single reconcile.

`block/rescue` presence-as-success must not survive the port: `esxinested.yml:27-54` treats an
existing VM as done, which adopts a half-cloned VM. The controller needs real conditions (created →
powered on → guest IP → tools → host added), not `state: present`.

### 13.5 The step after the change

`…-commands.sh` becomes roughly:

```sh
export KUBECONFIG=${SA_KUBECONFIG:-/var/run/vault/vsphere-ibmcloud-ci/vsphere-capacity-manager-kubeconfig}
NS=vsphere-infra-helpers
cat <<EOF | oc create -f -          # same shape as the Lease request: heredoc, name makes it idempotent
apiVersion: nested.openshift.io/v1alpha1
kind: NestedEnvironment
metadata:
  name: ${CLUSTER_NAME}            # host names derive from it
  namespace: ${NS}
  labels:
    boskos-lease-group: "${LEASED_RESOURCE}"
spec: ...                          # spec from the platform file + the lease the earlier step created
EOF
oc wait --for=condition=Ready nestedenv/$CLUSTER_NAME -n "$NS" \
  --timeout=$(( $(oc get nestedenv $CLUSTER_NAME -n "$NS" -o jsonpath='{.spec.timeoutSeconds}') + 600 ))s || {
  oc describe nestedenv/$CLUSTER_NAME -n "$NS" > $ARTIFACT_DIR/cr.txt
  oc get events -n "$NS" --sort-by=.lastTimestamp > $ARTIFACT_DIR/events.txt
  exit 1
}
# status → install-config.yaml rewrite, nested-inventory.json, vips.txt (as today)
```

Teardown step: `oc delete nestedenv -l boskos-lease-group="${LEASED_RESOURCE}" -n vsphere-infra-helpers
--wait=true --timeout=30m` — a label delete, exactly like the lease deprovision step. Teardown is
**explicit**: the job must never rely on namespace TTL to release the environment; `vsphere-infra-helpers`
is persistent anyway, which is why this works at all.

The step keeps its `credentials:` vault mount (for the `install-config.yaml` rewrite) and needs no new
one: `vsphere-capacity-manager-kubeconfig` is already mounted for the lease step. Its image can be any
image with `oc` and `jq` — `upi-installer`, which the vcm step already uses.

### 13.6 Tenancy and blast radius

One controller serves every concurrent vSphere job. That is the largest new risk in the doc, and it
is a risk the CLI does not have (a CLI can only break its own job):

1. **Cross-job deletion.** The `4.18` job must not delete `4.20`'s VMs. Enforced by: owner label on
   every created object, finalizer deletes only owner-labelled objects with matching `clusterName`,
   and the name-scoped rule in §5.3 becomes a controller invariant.
2. **Lease escape.** One shared vCenter identity can reach the whole leased vCenter. Every requested
   topology object (datacenter, cluster, datastore, network) must be validated to be **inside the
   referenced `Lease`** before any mutation; a CR that names a datacenter outside its lease is
   rejected, not executed. Because `spec.lease` names the lease owner's own object (§13.3), this is
   a read of the lease, not a trust of the job. The check is load-bearing, not defensive.
3. **Deleting leased objects.** Datacenter, cluster, datastore and network belong to the lease, never
   to us — the controller must refuse to delete them even when a CR asks.
4. **Rollout during a job.** A controller upgrade mid-run stalls provisioning; reconciles must be
   idempotent and CRs must survive restarts (they do — they are objects).
5. **Debuggability.** The job log no longer contains the provisioning trace. The step must dump
   `oc describe` + events, and the controller must copy per-CR logs into the CR's namespace so a
   failed job still explains itself (today: `ara` sqlite in `ARTIFACT_DIR`).
6. **Cross-namespace write access.** The job writes a CR into a namespace it does not own — either a
   RBAC grant or a scoped token (§13.2). Scope it to `get/create/delete` on `nestedenvironments` in
   that one namespace; no `list` wildcard, no access to the controller's Secret. The controller's own
   RBAC is a namespaced `Role` with **one** cluster-scoped exception: `get` on `namespaces`, because the
   sweep cannot tell a finished job namespace from a live one without asking, and guessing destroys
   running installers (§14.6). No `list`, no `watch`, nothing else.
7. **One owner key.** §5.3/§8 write `nested.openshift.io/owner` as a label on vSphere objects;
   §13 needs it as a label to select on. Standardise on the **label**, and have the controller also
   accept the annotation so an environment half-provisioned by an older run is still
   recognised.

### 13.7 Migration

M0–M6 in §10 are the plan; this section supplies the deployment and API shape they run inside. The
milestones that are specific to the operator face are:

1. **Scaffold with the kubebuilder `go/v4` layout** — `operator-sdk init --plugins=go/v4` (or
   `kubebuilder init`, which produces the same layout) — because the sibling repo on this cluster is
   scaffolded that way and `vsphere-capacity-manager-vcenter-ctrl/PROJECT` records it
   (`layout: go.kubebuilder.io/v4`). What we take: `config/{crd,rbac,manager,default}`,
   `make manifests` / `make generate` via controller-gen, `make deploy IMG=…` via kustomize, envtest.
   **What we do not take:** the `manifests.sdk.operatorframework.io/v2` and `scorecard` plugins,
   `make bundle`, CSVs, `Subscription`s, webhooks — deployment is a plain `oc apply`, so OLM packaging
   would be dead weight.
2. **One main, one scaffold.** `cmd/main.go` only. The scaffolder wrote it there; it stays. at the repo
   root; move it and keep everything else it generated that we use (`config/`, `PROJECT`).
   `make manifests` scans `paths="./..."`, so `+kubebuilder:rbac` markers on any package are collected.
3. **Pin controller-runtime to the server's minor, and take patches.** `vsphere02` is k8s 1.31; the
   pairing rises 1:1 per minor (cr `v0.17.3` → 0.29 libs, `v0.18.5` → 0.30, `v0.22` → 0.34,
   `v0.25` → 0.37), so the line is **cr `v0.19.x` with k8s `v0.31.x`**. Within that line, take the
   newest patch: the whole 0.31 patch series is the same API surface with fixes, and a stale patch is a
   vulnerability, not a stability guarantee. Moving a *minor* is a deliberate act: it would put a
   1.32+ client in front of a 1.31 API server.
4. **CRDs generated in CI, not committed.** `config/crd/bases` comes from `controller-gen` in the
   workflow before tests — the pattern `vsphere-capacity-manager-vcenter-ctrl/.github/workflows/ci.yml`
   already uses (envtest needs the CRDs anyway). Tests: envtest for the API, `vcsim` for vCenter, in one
   process.
5. `deploy.yaml` in this repo — Namespace, CRD, ServiceAccount, Role (namespaced: get/list/watch
   `nestedenvironments` + `status`, read its own Secret), Deployment with a pinned image and
   `imagePullPolicy: Always`. Applied by `oc apply` to `vsphere02`, exactly like
   `vsphere-capacity-manager-vcenter-ctrl`. Moving it into `clusters/build-clusters/vsphere02/…` as a
   GitOps manifest is the tidy end state, not a prerequisite.
6. The step ref change to `run_as_script` + `oc login`/`oc apply`/`oc wait`, the teardown ref, and one
   `credentials:` mount for the scoped token. This is the **entire** `openshift/release` diff.
7. Nothing else: no mirror entry, no `base_images`, no CI image build.

The milestone order is deliberate: M0 gets a CR to `Ready` on the build cluster before any vSphere code
exists, so installation, RBAC, the token and the finalizer are proven independently of provisioning. If
that step cannot land, the design stops there — cheaply — instead of after M3.

### 13.8 Cost, and the reason it may still be declined

- **A controller image exists, but it is not a CI image.** It is built and pushed to quay by
  `.github/workflows/ci.yml` (`make docker-build docker-push IMG=…`) and pulled by a Deployment with
  `imagePullPolicy: Always` — the pattern `vsphere-capacity-manager-vcenter-ctrl` already uses on
  `vsphere02`. No mirror entry, no `base_images`, no `openshift/release` image build.
- **The manifest needs an owner.** The controller can touch every leased vCenter on the build farm;
  that is the vSphere CI owners' component to operate, and it is a GitOps change reviewed by the
  build-farm owners (§12.6).
- **Two new failure domains** — the controller and its credentials — where the CLI had none.
- **The `.status` field is now a CI contract** and must be versioned like one.

**Verdict:** worth it *if* the goal is retiring the per-change step image and getting retry + leak
collection. Not worth it if the goal is fewer moving parts — then the answer is a one-shot pod running
an `Ensure*` binary, which is the design this section replaced and which the author no longer wants. The
core packages are the same either way, so the decision only changes where the loop lives.

---

## 14. Production failure modes and their defences

Ten ways this fails once it runs for a year, from the production review. Each is cheap to defend at
reconcile time and expensive to retrofit after a CI outage.

| # | Condition | What happens | Cheapest defence |
|---|---|---|---|
| 1 | A reconcile blocks for 20–40 min on one OVA deploy or guest-IP wait | controller worker pool starves; every other CR queues behind one slow vCenter | never block: `RequeueAfter` + status patch, `MaxConcurrentReconciles` ≥ peak concurrent jobs (§5.5) |
| 2 | 15 CRs hit the same leased vCenter at once | govmomi `TooManyTasks`, session throttling, synchronised retries | one client per vCenter, cached, with singleflight so concurrent reconciles cannot open fifteen sessions. **No per-vCenter semaphore or jitter yet**: `TooManyTasks` is retried by requeue, not throttled ahead of time |
| 3 | Controller restarts mid-wait (rollout, OOM) | in-memory requeue interval is lost; the CR sits in `Progressing` until the next resync | persist the next-poll time in `status.objects[].deadline`; re-list **all** environments at `SetupWithManager` — a `Ready` one's drift poll (§14.9) is lost to a restart too, and a deleting one has no event left to wake it |
| 4 | The step's `oc wait --timeout` expires first | job fails while the CR keeps provisioning an orphan; the next job reuses `CLUSTER_NAME` and collides | not left to step discipline: the step computes its wait from the CR itself — `oc get nestedenv -o jsonpath='{.spec.timeoutSeconds}'` + 10 min slack — and on expiry reports without deleting; the controller independently sets `Degraded`/`Timeout` at its own deadline, so the two cannot disagree |
| 5 | Finalizer held while vCenter is unreachable | `oc delete` hangs, `ci-op-*` namespace wedges in `Terminating` | finalizer deadline → `Degraded`/`DeletingBlocked`, then release and hand the remainder to the sweep. Abandonment is *recoverable*, not lost: the sweep selects by the `nested.openshift.io/owner` label on the vSphere objects, so it needs no CR — which is the only reason releasing the finalizer is safe |
| 6 | GC sweep deletes an environment another job is using | live nested vCenter torn down under a running installer | GC only when **both** gates pass: no `NestedEnvironment` of the owner's name exists **and** the `ci-op` namespace the VMs record as `nested.openshift.io/job-namespace` is gone. Never by label alone, and a VM that records no namespace is never swept. Inventory comes from the sweep credential Secret (its `<vcenter>.username` key set), and **any unscannable vCenter or datacenter means the pass destroys nothing** and says so. The namespace existence check is the one cluster-scoped RBAC grant (§13.6) |
| 7 | CR deletion races an in-flight vSphere task | the clone completes after the finalizer returns; the VM is orphaned and unlabelled | `CancelTask` is not guaranteed for clone/add-host, so the finalizer **polls the task to completion and then deletes its result**, requeueing while any task is active. Never delete a VM whose task is still running |
| 8 | The single shared credential expires or is locked | every reconcile fails at once and hot-loops | the cached client is **invalidated** when a failure looks like `NotAuthenticated`/`InvalidLogin`, so the next pass reconnects with the current Secret. A true circuit breaker (stop requeueing on all environments, back off minutes) is **not implemented**: today each environment backs off on its own 2-minute requeue |
| 9 | Controller outage leaves `Ready=True` stale | installer reads a dead vCenter address out of `.status` and fails 20 minutes later | `lastSyncTime` + `observedGeneration` are written and `Ready` requires a recent successful poll. **The step-side staleness check does not exist yet**: it lands with the step rewrite (M6) |
| 10 | One `vim25.Client` per reconcile, never logged out | session/descriptor exhaustion on the hosting vCenter after hundreds of reconciles | per-vCenter client cache with TTL and `Logout` on client error; export the session count as a metric |

Items 1–3 and 8 are the ones that only appear under concurrency, which is why they are cheap to miss in
a single-environment test and expensive to find in CI.

---

## Appendix A — Parity checklist (the definition of done)

Each row must be observable in a rehearsal run, and most of them are **not** observable through
`.status`. `Ready` means "the environment the installer needs exists", not "it matches the checklist".
The rows below are manifest-or-nothing: the rehearsal inspects the vSphere objects directly and
compares them with a recording of a reference environment. Treat that comparison, not the condition, as
the definition of done.

Status legend: **done** = implemented and unit-tested; **partial** = the mechanism exists, some inputs
of this row do not; **open** = not implemented.

| # | Behaviour | Implementation | Status |
|---|---|---|---|
| 1 | Prove the inputs before anything is cloned: both OVAs answer, the hosting vCenter answers and authenticates, and `spec.deploymentTarget`'s datacenter, cluster, datastore and networks exist | `phase/preflight` (`OVFUnreachable`, `VCenterUnreachable`, `DatacenterMissing`, …) | done — no lease step: an environment without `spec.lease` preflights identically |
| 2 | Derive topology from the spec (datacenters, clusters, hosts, networks) | `internal/platform` | done |
| 3 | Import an OVF into a template, or deploy from it directly | `vm.DeployFromOvf` | partial — the descriptor, property mapping and lease handshake are tested; disk upload (`lease.Wait` with real file items) is not, because vcsim transfers no bytes |
| 4 | Deploy a nested ESXi host: memory, CPUs, cores-per-socket, high shares, nested virtualisation, hardware v21 | `vm.CloneFromTemplate`, `vm/configSpec` | done |
| 5 | Attach and connect two vmxnet3 adapters on the deployment portgroup | `vm.CloneFromTemplate` (device changes); for an OVF deploy, `vm.ovfNetworkMappings` | done |
| 6 | Grow the data disk thinly to the configured size, adding it when the template has none | `vm.EnsureDisk`, `vm.ResizeDisk` | done |
| 7 | Power on, wait for guest addresses, wait for tools | `vm.PowerOn`, `vm.GuestAddress` | done |
| 8 | Deploy the vCenter appliance from its OVF | `vm.DeployFromOvf` | partial — same disk-upload caveat as row 3, and the real appliance is ~10 GB |
| 9 | vApp properties: `DeploymentOption.value`, `guestinfo.cis.*` (address family, DHCP, passwords, domain, autoconfig, shell, ssh) | `vcenter.VAppProperties`, split by `vm.ovfProperties` into OVF properties and `vm.SetVAppProperties` | done — the appliance marks autoconfig, root shell and ssh `userConfigurable="false"`, and the import RPC rejects those as OVF properties, so they are set as vApp properties after the import, as the Ansible does |
| 10 | Attach and connect the appliance's adapter | `vm.ovfNetworkMappings` (the OVF's own network name, mapped at import) | done |
| 11 | Power on, wait for the API to answer, then read its CA certificate | `vcenter/provider.go` (authenticated probe, `vsphere.CACert`) | done — the read follows the authenticated API probe and the phase requires the bundle to hold still across two passes before `Ready`, so a certificate regenerated during first boot cannot be published as final. Verified live: `status.vcenter.caCert` is byte-identical to the bundle the nested vCenter serves |
| 12 | Create the nested datacenters | `ensure.EnsureDatacenter` | done |
| 13 | Create clusters with DRS and HA enabled | `ensure.EnsureCluster` | done — DRS fully automated, HA without admission control and the `das.ignore*` advanced settings, exactly what the Ansible sets (addhosts_vcenter.yml:50-70); asserted field by field by `TestClusterConfigSpecMatchesTheAnsible` |
| 14 | Add the ESXi hosts to their clusters | `ensure.EnsureHost` | done |
| 15 | Host power policy, host auto-start, HBA rescan | `ensure.EnsurePowerPolicy`, `EnsureHostAutoStart`, `RescanHba`, fabric step `host config` (between `hosts` and `datastores`) | done — verified on the leased hosts: power policy `static` (= high-performance), auto-start enabled with delay 100 / `guestShutdown` / heartbeat, and the rescan ran before the datastore step. The per-VM start order is carried over on rewrite. vcsim models only the rescan, so the other two are covered by unit tests plus that live check |
| 16 | A VMFS datastore per host (and optional NFS mounts) | `ensure.EnsureVmfsDatastore` + `HostVMFSCreator`, `EnsureNfsDatastore` + `HostNasCreator` | done — verified live on the leased lab: the VMFS format and the per-host mount (`np-live-7`), and the shared NFS datastore from `spec.sharedDatastore.nfs` mounted on every host (`np-live-9`, `esxcli storage nfs list` shows the export mounted read-write). **The backing datastore matters**: a vSAN-backed virtual disk rejects the SCSI-2 reservations VMFS creation needs ("FSS: type [vmfs6] => Not supported"), so the environment must place its data disk on non-vSAN storage or the hosting hosts must set `/VSAN/FakeSCSIReservations=1`. The post-format HBA rescan is exercised in the `host config` step; vcsim models only that part |
| 17 | vMotion on vmk0, exit maintenance mode | `ensure.EnsureHostVmotion`, `EnsureHostNotInMaintenance`, in the `host config` step | done — verified on the leased hosts: `vmk0` is selected for the vmotion nic type. Maintenance exit is a no-op here (the hosts are never in maintenance) but converges a host added in maintenance by another tool; vcsim models `ExitMaintenanceMode` so that half is end-to-end tested, and `SelectVnicForNicType` has no simulator support so the vMotion half rests on unit tests plus the live check |
| 18 | Resource pool `ipi-ci-clusters` | `ensure.EnsureResourcePool` | done |
| 19 | Distributed switch (MTU 9000, one uplink), host uplink, untagged portgroup | `ensure.EnsureDvs`, `EnsureDvsPortGroup`, `EnsureDvsHostMember` | done — the switch (version resolved from the vCenter, not pinned to the Ansible's 6.6.0), its MTU, the untagged portgroup and the host join with `vmnic1` are all wired into `steps()`. The join used to be rejected with `DvsOperationBulkFault → InvalidArgument "A specified parameter was not correct: spec.vmwareSetting"`; the cause was a hand-built `ProductInfo` making a malformed switch, and sending none fixed it (`8b4a206`), verified live |
| 20 | Zone/region tag categories, tags, attach to datacenter and cluster | `ensure.EnsureTagCategory`, `EnsureTag`, `AttachTag`, `VAPITags` | done |
| 21 | DRS host group per failure domain, membership exact | `ensure.EnsureHostGroup` | done |
| 22 | Install the appliance's certificates | `vcenter/certs.FetchCABundle`, `phase/vcenter` `certificate` | done — no guest operations were needed: the reference never installs into a guest, it publishes `certs/lin/*` from `/certs/download.zip` as `additional_ca_cert.pem`, which is what this does. The CRL that `c_rehash` writes beside each certificate is skipped, the bundle order is stable, and the read happens only after the authenticated API probe (first boot regenerates the certificate). Verified live: `status.vcenter.caCert` is byte-identical to the bundle the nested vCenter serves |
| 23 | Report the inventory the installer needs (vCenter address, CA, per-host addresses) | `status.vcenter` (server, address, caCert), `status.objects` (per-host addresses) | done — address, the trusted CA bundle and every host address are in status; the wider inventory (per-zone datastore and network names for the installer) is still read from the objects list rather than published as fields |
| 24 | Teardown in reverse order, with a bounded grace period | `phase/fabric` `DeleteStep` order + finalizer | done |
| 25 | Reclaim VMs an abandoned environment left behind, reading no lease | `controller.Sweeper` (owner annotation + recorded job namespace + namespace existence check; inventory from the sweep Secret) | done — a missing ClusterRole or an unreadable namespace makes the pass destroy nothing and report it |

## Appendix B — Evidence index

| Claim | Where |
|---|---|
| The step's script is mounted from the release repo | `release/ci-operator/step-registry/ipi/conf/vsphere/nested/ipi-conf-vsphere-nested-ref.yaml` (`run_as_script: true`) |
| Step image and env contract | `…/ipi-conf-vsphere-nested-ref.yaml` |
| Zones/host-groups shims write the platform file | `…/zones/…-commands.py`, `…/host-groups/…-commands.py` |
| Consumers of the chain | `…/cucushift/installer/rehearse/vsphere/ipi/nested/*/`, `…/openshift/e2e/vsphere/nested/openshift-e2e-vsphere-nested-workflow.yaml` |
| `SHARED_DIR` = 1 MiB Secret, flat files | `…/openshift-observability/qe-agent/README.md:5,144,157-190` |
| Terraform state-tarball pattern | `…/quay/provisioning-storage-s3/*-commands.sh`, `…/quay/deprovision/*-commands.sh` |
| Build-cluster RBAC (no CRD/operator rights) | `release/clusters/build-clusters/vsphere02/ci-operator/admin_ci-operator_rbac.yaml` |
| `vm-operator` cannot resize non-boot disks | `vm-operator/pkg/providers/vsphere/vmlifecycle/create_clone.go:158-170` |
| `vm-operator` nested-HV support | `vm-operator/api/v1alpha6/virtualmachine_compute_types.go:166-170` |
| Steps get build-farm SA credentials and in-namespace RBAC | `release/ci-operator/step-registry/ipi/install/rbac/ipi-install-rbac-commands.sh:7-15` |
| Supported "CI step drives a controller" pattern | `…/ephemeral/namespace/reserve/ephemeral-namespace-reserve-ref.yaml:5-8` (vault token), `…-commands.sh:44` (`oc login` to the ephemeral cluster), `:63-67` (`bonfire` creates the cluster-scoped CR) |
| Job namespaces are reaped by TTL, not by the job | `clusters/build-clusters/build-shared/ci-ns-ttl-controller/ci-ns-ttl-controller_deployment.yaml`, `admin_ci-ns-ttl-controller_rbac.yaml` |
| Controllers on build farms are installed by GitOps manifests | `clusters/build-clusters/build-shared/multiarch-tuning-operator/admin_01-operator.yaml:23-35` |
| Controller deployed to the build farm by direct `oc apply`, image from quay | `vsphere-capacity-manager-vcenter-ctrl/deploy.yaml:31`, `README.md:32-36`, `.github/workflows/ci.yml` |
| `ci/nested-environment-builder` is a mirror of a quay image | `core-services/image-mirroring/_config.yaml:364-365` |
| Step script is mounted from the release repo, not the image | `…/ipi-conf-vsphere-nested-ref.yaml:1-8` (`run_as_script: true`, `commands: …-commands.py`) |
