# Design: `nested-provisioner`

| | |
|---|---|
| **Status** | Draft — for review |
| **Replaces** | [`openshift-eng/nested-ova-ansible`](https://github.com/openshift-eng/nested-ova-ansible) (1,277 lines, 9 playbooks) |
| **Runs from** | OpenShift CI (Prow / `ci-operator`), step `ipi-conf-vsphere-nested` |
| **Language** | Go |
| **State** | None. Ownership is derived from names. |
| **Code reuse** | `cluster-api-provider-vsphere` (`pkg/session`, `pkg/services/govmomi/*`), `vm-operator` (`pkg/providers/vsphere/*`, `pkg/util/vsphere/client`) |

---

## 1. Problem

### 1.1 What exists today

`nested-ova-ansible` builds a nested vSphere environment — nested ESXi appliance VMs plus one
vCenter appliance — on an already-leased hosting vCenter, then configures that nested vCenter
(datacenters, clusters, DRS/HA, hosts, datastores, a distributed switch, tags, host groups) so
that a downstream installer step can deploy OpenShift into it.

Size and shape:

| File | Lines | Role |
|---|---|---|
| `main.yml` | 199 | orchestration: media resolution, topology derivation, phase ordering |
| `addhosts_vcenter.yml` | 218 | DC/cluster/DRS/HA, add hosts, HBA/disk discovery, datastores, vMotion, resource pool |
| `vcnested.yml` | 148 | VCSA OVA deploy + vApp properties + readiness waits |
| `esxinested.yml` | 139 | nested ESXi clone + hardware + NICs + disk resize + readiness waits |
| `tagging.yml` | 104 | zone/region tag categories, tags, attachment |
| `dvs_hosts_vcenter.yml` | 70 | dvSwitch, host uplinks, portgroup |
| `create_datastore.yml` | 58 | VMFS datastore per host, NFS mounts |
| `host_groups.yml` | 42 | DRS host groups |
| `getcerts.yml` | 40 | vCenter certificate download + install |
| `group_vars/all.yml`, `platform.example.yaml`, `hosts`, `Containerfile`, `*.sh` | ~259 | inputs, image, entrypoints |

Appendix A enumerates the 18 discrete tasks these playbooks perform. That list is the acceptance
criteria for this project.

### 1.2 Why it should be replaced

1. **Untyped control flow.** Topology is parsed into `platform_spec`, spread across
   `host_indexed_failure_domains`, re-joined through `hostvars[groups['esxi'][my_idx]]`, and indexed
   with `index_var` in six different loops (`main.yml:44-80`, `addhosts_vcenter.yml:83-113`). A
   mistake is a Jinja `undefined` at runtime, not a compile error.
2. **Serial where it should be parallel.** `main.yml:155` sets `serial: 1` and the DVS step inserts
   `pause: seconds: 10` twice (`dvs_hosts_vcenter.yml:32,56`). Deploying a nested ESXi VM is
   dominated by OVA copy + guest boot (~8–12 min); with 4 hosts the job pays that four times.
3. **Not reproducible.** `Containerfile:12` runs
   `pip install --upgrade git+https://github.com/vmware/vsphere-automation-sdk-python.git`, and
   `pip install ansible` is unpinned. The vSphere SDK that actually talks to vCenter changes
   whenever the image is rebuilt.
4. **Implicit knowledge in comments.** `esxinested.yml:57` — "vmware_guest fails to enable nics
   correctly so change the networks via vmware_guest_network". `esxinested.yml:134-139` — wait for
   TCP/443 because ESXi is still installing after Tools comes up. This is real domain knowledge with
   no test behind it.
5. **Retry loops as error handling.** `esxinested.yml:105-113` polls guest info 120×5s;
   `vcnested.yml:128-140` polls the vCenter API 30×60s; `addhosts_vcenter.yml:98-113` retries host
   add 3×30s. Four different retry styles, no shared timeout budget, no cancellation.

None of this is a reason to distrust the Ansible's *behaviour* — it is a reason to stop maintaining
the behaviour in YAML.

---

## 2. Constraints (what the CI harness permits)

All of the following were verified in `openshift/release` and are the reason the design looks the
way it does.

| Constraint | Evidence | Consequence |
|---|---|---|
| Each step runs in **its own pod** | `ci-operator` semantics; the nested provisioner reads `$SHARED_DIR/LEASE_single.json` written by an earlier step in a different pod (`ipi-conf-vsphere-nested-commands.py:50`) | No shared filesystem, no long-lived process across steps |
| `SHARED_DIR` is a **1 MiB Kubernetes Secret** that carries **flat files only** | `ci-operator/step-registry/openshift-observability/qe-agent/README.md:5,144,157-190` | Cannot hold an IaC state tree; cannot hold a large inventory. Small JSON/YAML only |
| `ARTIFACT_DIR` is uploaded to GCS **after** the step and is not shared | same README, artifact upload section | Good for logs, useless as a state or inter-step channel |
| Steps have **no build-cluster API access**; `ci-operator` SA has no CRD/operator rights on `vsphere02` | `clusters/build-clusters/vsphere02/ci-operator/admin_ci-operator_rbac.yaml` | Anything requiring an in-cluster CRD/operator (PKO) is out |
| Credentials arrive as a **vault mount** | `nested-ova-ansible` step: `collection: vsphere`, `group: ibmcloud/ci`, `mount_path: /var/run/vault/vsphere-ibmcloud-ci` | Secrets are files, not env vars |
| The vCenter slice is **leased**, and the lease is the real lifecycle | `CLUSTER_PROFILE_NAME=vsphere-elastic`, `$SHARED_DIR/LEASE_single.json` → `GOVC_URL/CLUSTER/DATACENTER/DATASTORE/NETWORK`, `vcpus`, `memory` | The job creates and destroys inside a leased scope; leaks are bounded by lease expiry |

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
| **Go CLI over govmomi, ensure-by-name** | yes | yes | pinned Go modules, single binary | delete by name; nothing to leak | **Selected** |
| Keep Ansible, restructure | yes | yes | fixable (pin collections) | as today | Rejected: keeps the YAML control flow, which is the actual problem |
| Terraform / OpenTofu | yes (precedent) | yes | yes | state tarball in `$SHARED_DIR` | Rejected: DSL, state plumbing, 1 MiB budget; buys nothing |
| Pulumi (+ `pulumi-command`) | yes (precedent) | yes | yes | remote backend or tarball | Rejected: state without state's benefits; program-level side effects are preview-unsafe |
| Pulumi Kubernetes Operator | no | no | n/a | n/a | Rejected: needs a long-lived operator + build-cluster RBAC that does not exist |
| CAPV / actuator-pkg as a controller | no | no | n/a | reconcile loop | Rejected: wrong layer — wants a management cluster |
| `vm-operator` | yes | yes | yes | CR-driven | Rejected: no fabric operations (DC/cluster/DVS/datastores/hosts) and boot-disk-only resize, which blocks the nested ESXi data disk |

---

## 4. Decision

Build a single Go binary, `nested-provisioner`, that talks to the hosting vCenter over govmomi,
performs the 18 tasks as ordered, cancellable Go code, and **keeps no state file**. It runs as the
existing Prow step image, honouring the existing input and output contract.

Three properties make this a strict improvement:

1. **Ownership by name replaces state.** Every object the provisioner creates has a name derived
   from `CLUSTER_NAME` (§5.3) — the same convention the Ansible already uses for `state: absent`.
   `up` is therefore idempotent and re-runnable after a partial failure; `down` needs no state file
   and works even if `up` never finished.
2. **Concurrency is free.** Hosts are independent; `errgroup` with a bounded limit turns N×T into
   ~T. This is the largest wall-clock win available and it does not exist in the Ansible.
3. **The implicit knowledge becomes testable.** Waits become typed polls with budgets; the NIC
   workaround becomes a function with a comment and a test; vcsim gives a local fixture.

---

## 5. Architecture

### 5.1 CLI surface

```
nested-provisioner up     --platform <file> [--concurrency N] [--timeout 90m]
nested-provisioner down   --platform <file> [--stale] [--prefix <name>]
nested-provisioner status --platform <file>
nested-provisioner verify --platform <file>          # post-conditions for the installer step
```

- `up` — ensure every object exists and matches; print a plan-like summary of what it created versus
  found; exit non-zero on the first unrecoverable error, after attempting teardown of whatever *it*
  created in this run (see §5.7).
- `status` — the `preview` substitute: list each expected object, whether it exists, and whether it
  drifts. Cheap, read-only, safe to run on failure.
- `down` — delete in reverse dependency order. `--stale` sweeps by name prefix for leaked
  environments (replaces `vsphere_remove.yml` + `cronjob.yml`).
- `verify` — assert what the next CI step needs: hosts connected, cluster has N hosts, datastore
  visible, portgroup present, vCenter API answering. Fails with a precise message instead of letting
  the installer fail 20 minutes later.

Global flags: `--log-level`, `--artifacts <dir>` (defaults to `$ARTIFACT_DIR`), `--dry-run`.

### 5.2 Package layout

```
cmd/nested-provisioner/          main.go, cobra wiring only
internal/platform/              platform.yaml -> typed structs; defaults; validation
internal/vsphere/               session, finder, task waits, property waits
internal/vsphere/ensure/        EnsureDatacenter, EnsureCluster, EnsureHost, EnsureVmfsDatastore,
                                EnsureNfsDatastore, EnsureDvs, EnsurePortGroup, EnsureResourcePool,
                                EnsureTag/Category, EnsureHostGroup
internal/vsphere/vm/            DeployFromOvf, CloneFromTemplate, ResizeDisk, AddNics, PowerOn, WaitReady
internal/vsphere/guest/         guest-ops: run command in guest (cert install)
internal/phase/media/           Content Library + item sync from OVA URL
internal/phase/vms/             ESXi hosts (parallel) then vCenter
internal/phase/fabric/          the nested vCenter configuration half
internal/phase/teardown/        reverse-order delete + stale sweep
internal/inventory/             writes nested-inventory.json, install-config.yaml mutation
```

The `internal/` boundary is deliberate: nothing here is a public library yet. If the ensure helpers
prove generally useful, they can be lifted into an exported package later without a design change.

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

- **Ownership is scoped by prefix.** `down --prefix <CLUSTER_NAME>` must never delete an object that
  does not carry the prefix, and must never delete a leased object (`datacenter`, `computeCluster`,
  `datastore`, `networks` from `LEASE_single.json`) — those belong to the lease, not to us.
- **A collision is an error, not an adoption.** If `<CLUSTER_NAME>-1` exists but was not created
  with our OVF (detectable by annotation `nested-provisioner/owner=<CLUSTER_NAME>` written at create
  time), stop and report. CI naming includes `NAMESPACE` + `UNIQUE_HASH`, so collisions indicate a
  real bug.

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

`up` prints a plan first (`--dry-run` does only this):

```
would create  vcenter   ns-vcenter        (4 vCPU, 19 GB, tiny, dhcp)
would create  esxi      cluster-1-1       (6 vCPU, 24 GB, nested-HV, 2 NICs, +1024 GB disk)
exists        cluster   cicluster-nested-0
drift         dvs       dvSwitch-nested-cidatacenter-nested-0   mtu 1500 -> 9000
```

### 5.5 Concurrency

```go
g, ctx := errgroup.WithContext(ctx)
g.SetLimit(cfg.Concurrency)          // default: len(hosts), capped by --concurrency
for i, host := range hosts {
    g.Go(func() error { return vms.ProvisionHost(ctx, host) })
}
```

Ordering is expressed by `go` statement position, not a state graph: ESXi hosts run in parallel,
VCSA runs after them (it needs nothing from them, but the hosting cluster capacity does), fabric
phases are sequential because they mutate shared vCenter objects. Every phase takes the run `ctx`
so a timeout cancels in-flight vSphere tasks.

### 5.6 Waits and guest interaction

| Wait | Implementation | Budget |
|---|---|---|
| VM powered on | `object.Task.WaitForResult` on `PowerOnVM_Task` | run context |
| Guest IP | `mo.VirtualMachine.WaitForIP` (govmomi) | 20 min |
| Tools running | `property.Wait` on `guest.toolsRunningStatus` | 20 min |
| ESXi accepting API | `net.DialTimeout` tcp/443, `wait.PollUntilContextTimeout` | 15 min |
| vCenter API answering | `govmomi` `About` call with backoff | 30 min |

All of these are the same three primitives (poll, dial, task-wait) with different predicates, which
is the point: one timeout budget, one cancellation path, structured errors that say which host and
which wait failed.

In-guest work (certificate installation, currently `getcerts.yml` with `get_url` + SSH) uses
`guest.StartProgramInGuest` via the Tools channel that is already up. No SSH keys, no
`ansible_ssh_extra_args`, no separate credential path.

### 5.7 Failure semantics

- **Exit codes:** `0` success; `1` unrecoverable error; `2` precondition failure (lease invalid,
  platform file unreadable, credentials missing) — distinguishable in CI logs.
- **Partial-failure cleanup:** on failure `up` calls `down` for the objects it created *in this run*
  (tracked in memory, not on disk), best-effort with a short timeout, then reports what it left
  behind. This is better than the Ansible's behaviour and better than a state tarball, because it
  does not depend on a file having been written.
- **Leaks:** `down --stale --prefix <CLUSTER_NAME>` is safe to run from a periodic job; it only
  removes objects carrying our owner annotation *and* the prefix.
- **Logs:** per-object structured logs to stdout; per-VM task traces to `$ARTIFACT_DIR`.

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
| `hack/vcresearch/nic-unit-numbers/main.go` | a standalone, dependency-light govmomi program (Content Library + vApp + device layout) | use as the structural template for our `cmd/` and for local experiments |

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

---

## 7. Prow integration

The step contract does not change, so no consumer needs editing.

**Image.** `nested-environment-builder` is rebuilt from this repository: multi-stage
`golang:1.2x` → `ubi9/ubi-micro` (or `static`), producing `/usr/local/bin/nested-provisioner`.
The `Containerfile` drops Ansible, `pyvmomi`, `envsubst`, `envbash`, `ara` and the unpinned vSphere
SDK; it keeps `govc` as an operator escape hatch for debugging.

**Refs** (unchanged names, new commands):

| Ref | Today | After |
|---|---|---|
| `ipi-conf-vsphere-nested` | `run_as_script: true`, `commands: …-commands.py` → `ansible_runner` → `ansible-playbook main.yml` | `run_as_script: true`, `commands: …-commands.sh` → `nested-provisioner up --platform "$SHARED_DIR/nested-ansible-platform.yaml"` |
| `ipi-conf-vsphere-nested-zones` | python shim writing `nested-ansible-platform.yaml` | **unchanged** |
| `ipi-conf-vsphere-nested-host-groups` | python shim writing `nested-ansible-platform.yaml` | **unchanged** |

**Chains and workflows** — also unchanged: `ipi-conf-vsphere-nested-{zones,host-groups}-chain`,
`cucushift-installer-rehearse-vsphere-ipi-nested-{zones,host-groups}-provision`,
`openshift-e2e-vsphere-nested-workflow`, `openshift-e2e-vsphere-host-groups-workflow`.

**Input contract (must match byte-for-byte):**

| Input | Source |
|---|---|
| `SHARED_DIR/nested-ansible-platform.yaml` | written by the zones/host-groups shim |
| `SHARED_DIR/LEASE_single.json` | lease step (`status.server`, `status.topology.*`, `spec.vcpus`, `spec.memory`) |
| `GOVC_URL/USERNAME/PASSWORD/DATACENTER/DATASTORE/CLUSTER/NETWORK` | lease-derived env, as today |
| `CLUSTER_NAME`, `NAMESPACE`, `NESTED_PASSWORD`, `HOSTS_PER_FAILURE_DOMAIN`, `VCPUS`, `MEMORY`, `DISKGB` | step env |
| `VCENTER_VERSION` (7/8), `NESTED_DATACENTERS`, `NESTED_CLUSTERS`, `USING_NESTED_SHARED_DATASTORE`, `HOSTS` | step env |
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
`ARTIFACT_DIR`, never `SHARED_DIR`. `nested-provisioner status` output is the exception — it is
small by construction.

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

Two safety rules, both enforced in code: never delete an object from `LEASE_single.json`, and never
delete an object whose `nested-provisioner/owner` annotation does not match this run's
`CLUSTER_NAME`.

If a vCenter is unresponsive during teardown, `down` falls back to deleting the VMs via the
*hosting* vCenter (which is what actually reclaims the resources) and logs the fabric objects it
could not reach. This is the case `vsphere_remove.yml` handles today, and it is why the sweep is
name-based rather than state-based.

---

## 9. Testing

1. **Unit** — pure functions: platform parsing, name derivation, plan rendering, drift comparison,
   inventory serialisation. No network.
2. **govmomi simulator (`vcsim`)** — in-process simulator for the ensure functions: datacenter,
   cluster, host, datastore, DVS, portgroup, tags, host groups. Deploy-from-OVA against vcsim is
   limited (no real OVF import), so the VM path is covered by a fixture-driven fake at the
   `object.*` boundary. `govmomi/govc/test` and `vm-operator`'s vcsim builder are the models.
3. **Leased integration** — a developer target that runs `up` + `verify` + `down` against a real
   leased nested-capable vCenter. Manual, opt-in, documented in `docs/developing.md`.
4. **Prow rehearsal** — the real acceptance test: run the existing rehearsal jobs
   (`cucushift-installer-rehearse-vsphere-ipi-nested-zones-provision` and the host-groups variant)
   against a `ci-operator` config pointing at this image. Parity means those jobs pass unchanged.
5. **Parity matrix** — Appendix A is executed as a checklist against every rehearsal run, including
   the fields that are easy to lose in a rewrite (hw version 21, cpu/mem shares high, nested-HV,
   disk unit 2, DVS MTU 9000, HA advanced settings).

---

## 10. Milestones

| # | Milestone | Exit criteria |
|---|---|---|
| M0 | Skeleton: CLI, platform parsing, session, `status` | `status` reports the leased inventory correctly against a real vCenter |
| M1 | Media + ESXi VMs (parallel) | N ESXi VMs deployed, nested-HV, 2 NICs, data disk; `WaitForIP`/443 satisfied |
| M2 | VCSA OVA + vApp properties | vCenter API reachable; `DeploymentOption.value` and `guestinfo.cis.*` set |
| M3 | Fabric: DC, cluster, DRS/HA, hosts, datastores, DVS, tags, host groups, RP | `verify` passes; nested vCenter matches the Ansible's output object-for-object |
| M4 | Certs via guest ops | certs installed without SSH |
| M5 | Teardown + stale sweep | `down` removes everything; `down --stale` finds a deliberately abandoned env |
| M6 | CI cutover | rehearsal jobs green with the new image; Ansible repo archived |

M1 is the first milestone worth reviewing in code: it forces the session, the wait primitives, the
OVF/template path and the NIC quirk into their final shape.

---

## 11. Risks

| # | Risk | Mitigation |
|---|---|---|
| R1 | Guests are **DHCP** today (`guestinfo.cis.appliance.net.mode=dhcp`); a Go rewrite that assumes static IPs breaks the leased-network assumption | Keep DHCP; assert at `verify` time that the guest got an address. Do not add IPAM |
| R2 | Portgroup name may not be RFC 1123 safe (a bare `VM Network` breaks name derivation in the named-network path) | Validate at parse time and fail early with the offending name; document the constraint |
| R3 | Nested ESXi needs the **non-boot** disk resized to `DISKGB` (unit 2). `vm-operator` only handles the boot disk — copying its code without extending it silently produces hosts with no datastore | Explicit `ResizeDisk(unit=2)` in M1 exit criteria and a test |
| R4 | vcsim does not model OVF import or nested-hosting behaviour, so a green unit suite can hide a broken deploy | Fake at the `object.*` boundary for VM paths; treat leased integration + rehearsal as the real gate |
| R5 | Rewrite loses tacit behaviour (hw v21, shares, HA advanced settings, maintenance-mode exit) | Appendix A parity checklist executed per rehearsal run; assert each field in `verify` |

---

## 12. Open questions

1. **Upstream home.** `jcpowermac/nested-provisioner` → `openshift-eng/nested-provisioner`? Decides
   licensing (Apache-2.0) and the image build location in `openshift/release`.
2. **`getcerts` scope.** Does the cert step need to survive, or is it only required for a
   non-default vCenter certificate test path? If it stays, guest-ops is the implementation; if it
   can be dropped, M4 disappears.
3. **`vips.txt` and `nested-inventory.json` consumers** — enumerate them before changing shape.
   They are the least-documented part of the output contract.
4. **`USING_NESTED_SHARED_DATASTORE`** semantics are currently a flag passed into the Ansible with
   no visible branch in the playbooks read for this design; confirm intent before encoding it.
5. **Do we keep a `govc` escape hatch in the image?** (Recommendation: yes, for debugging only,
   never in the code path.)

---

## Appendix A — Parity checklist (the definition of done)

Each row must be observable in `verify` or in a rehearsal run.

| # | Task | Ansible anchor | Go |
|---|---|---|---|
| 1 | Resolve OVA media by version | `main.yml:24-36`, `group_vars/all.yml:vc_assets` | `phase/media` |
| 2 | Derive topology from platform spec | `main.yml:37-92` | `platform` |
| 3 | Sync OVA → template / Content Library | (CI-side today), `vcnested.yml:43-54` | `phase/media`, `vm.DeployFromOvf` |
| 4 | Deploy nested ESXi from template: mem/cpu/cores, shares high, **nested-HV**, hw v21 | `esxinested.yml:36-54` | `vm.CloneFromTemplate` |
| 5 | Attach + connect 2× vmxnet3 on the deployment portgroup | `esxinested.yml:56-77` | `vm.AddNics` |
| 6 | Resize **disk unit 2** to `DISKGB` thin | `esxinested.yml:79-92` | `vm.ResizeDisk` |
| 7 | Power on, wait IP, wait Tools, wait 443 | `esxinested.yml:94-138` | `vm.WaitReady` |
| 8 | Deploy VCSA from library OVF | `vcnested.yml:43-54` | `vm.DeployFromOvf` |
| 9 | vApp props: `DeploymentOption.value`, `guestinfo.cis.*` (dhcp, passwords, domain, autoconfig, ssh, shell) | `vcnested.yml:61-100` | `vm.SetVAppProps` |
| 10 | Attach + connect 1 NIC | `vcnested.yml:55-60` | `vm.AddNics` |
| 11 | Power on, wait IP (20 min), wait vCenter API, wait 443 | `vcnested.yml:104-148` | `vm.WaitReady` |
| 12 | Create datacenters | `addhosts_vcenter.yml:37-42` | `ensure.EnsureDatacenter` |
| 13 | Create clusters; DRS fullyAutomated; HA on with `das.ignoreInsufficientHbDatastore`, `das.ignoreRedundantNetWarning` | `addhosts_vcenter.yml:43-70` | `ensure.EnsureCluster` |
| 14 | Add ESXi hosts to vCenter | `addhosts_vcenter.yml:98-113` | `ensure.EnsureHost` |
| 15 | Host power policy high-performance, host auto-start, HBA rescan | `addhosts_vcenter.yml:115-174` | `ensure.EnsureHost` (sub-calls) |
| 16 | VMFS datastore per host + NFS mounts | `addhosts_vcenter.yml:169-175`, `create_datastore.yml` | `ensure.EnsureVmfsDatastore`, `EnsureNfsDatastore` |
| 17 | vMotion on vmk0, exit maintenance mode | `addhosts_vcenter.yml:176-204` | `ensure.EnsureHost` |
| 18 | Resource pool `ipi-ci-clusters` | `addhosts_vcenter.yml:205-212` | `ensure.EnsureResourcePool` |
| 19 | DVSwitch (6.6.0, MTU 9000, 1 uplink), add hosts on vmnic1, portgroup (VLAN 0, 120 ports, static) | `dvs_hosts_vcenter.yml` | `ensure.EnsureDvs`, `EnsurePortGroup` |
| 20 | Zone/region tag categories + tags + attach to DC/cluster/host | `tagging.yml` | `ensure.EnsureTag` |
| 21 | DRS host groups per zone | `host_groups.yml` | `ensure.EnsureHostGroup` |
| 22 | vCenter certs | `getcerts.yml` | `phase/certs` (guest ops) — see §12 Q2 |
| 23 | Inventory dump | `main.yml:195-199` | `inventory` |
| 24 | Teardown | `vsphere_remove.yml` | `phase/teardown` |

## Appendix B — Evidence index

| Claim | Where |
|---|---|
| Step runs the Ansible via `ansible_runner` | `release/ci-operator/step-registry/ipi/conf/vsphere/nested/ipi-conf-vsphere-nested-commands.py:84-86` |
| Step image and env contract | `…/ipi-conf-vsphere-nested-ref.yaml` |
| Zones/host-groups shims write the platform file | `…/zones/…-commands.py`, `…/host-groups/…-commands.py` |
| Consumers of the chain | `…/cucushift/installer/rehearse/vsphere/ipi/nested/*/`, `…/openshift/e2e/vsphere/nested/openshift-e2e-vsphere-nested-workflow.yaml` |
| `SHARED_DIR` = 1 MiB Secret, flat files | `…/openshift-observability/qe-agent/README.md:5,144,157-190` |
| Terraform state-tarball pattern | `…/quay/provisioning-storage-s3/*-commands.sh`, `…/quay/deprovision/*-commands.sh` |
| Build-cluster RBAC (no CRD/operator rights) | `release/clusters/build-clusters/vsphere02/ci-operator/admin_ci-operator_rbac.yaml` |
| `vm-operator` cannot resize non-boot disks | `vm-operator/pkg/providers/vsphere/vmlifecycle/create_clone.go:158-170` |
| `vm-operator` nested-HV support | `vm-operator/api/v1alpha6/virtualmachine_compute_types.go:166-170` |
