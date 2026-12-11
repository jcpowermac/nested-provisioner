# Architecture

How the operator runs, as the code runs today. Every diagram below was read off the source named
beside it, not off `docs/design.md`; where the two disagree, §"Where design and code disagree" says
so and this page describes the code.

Entry points: `cmd/main.go` for the process, `internal/controller/` for the loop, `internal/phase/*`
for what each phase does, `internal/vsphere/` for the vSphere calls.

## The process

`cmd/main.go` builds one manager and hands it the reconciler, the shared client cache, the phase
slice and the sweep. Flags that change behaviour:

| Flag | Default | What it sets |
|---|---|---|
| `--namespace` (or `WATCH_NAMESPACE`) | empty, watch everything | scopes the cache and every list. The deployed RBAC is a namespaced `Role`, so the deployed watch is one namespace |
| `--max-concurrent-reconciles` | `8` | worker pool, and the per-phase host cap in `vms` |
| `--sweep-interval` | `30m`, `0` disables | the GC sweep's timer |
| `--sweep-credentials-secret` | `nested-vcenter` | the Secret the sweep uses, because the CR that named one may be gone |
| `-v` | `0` | `0` is info, `1+` is debug |

Phases are constructed in the order they run, and that slice is the phase list — there is no
registry, no ordering field, no state machine:

```go
phases := []controller.Phase{
    preflight.New(nil, mgr.GetClient(), cache),    // inputs proven before anything is cloned
    vms.New(provisioner, maxConcurrentReconciles), // the nested ESXi hosts
    vcenter.New(appliance),                        // a guest of the hosts, so it runs after them
    fabric.New(nestedFabric),                      // the nested vCenter's own configuration
}
```

One `vsphere.Cache` is shared by all of them and by the sweep: one connection per vCenter endpoint,
`singleflight` so concurrent reconciles cannot open several, closed on shutdown. The
`corev1.Secret` is excluded from the cache (`DisableFor`), which is why the RBAC grants `get` on
Secrets and not `list`/`watch`. The `Sweeper` is added as a manager `Runnable`, not a controller,
because what it looks for has no object to watch.

## 1. Reconcile pipeline

`internal/controller/nestedenvironment_controller.go`, `phase.go`.

```mermaid
flowchart TD
    A["NestedEnvironment spec change (metadata.generation), or a requeue"] --> B[Get the CR]
    B -->|not found| Z[Return, nothing to do]
    B --> C[Capture statusBase: the patch diffs against it]
    C --> D[platform.Derive spec into a Topology]
    D --> E{deletionTimestamp set?}
    E -->|yes| F[finalize, see the teardown diagram]
    E -->|no| G{finalizer present?}
    G -->|no| H[Add finalizer and patch. A conflict requeues in 2m]
    G -->|yes| I{Derive failed?}
    H --> I
    I -->|yes| J[Degraded InvalidSpec plus 2m requeue]
    I -->|no| K{Provisioned or Ready already true?}
    K -->|no| L{now past creationTimestamp plus timeoutSeconds?}
    L -->|yes| M[Degraded Timeout plus 2m requeue]
    L -->|no| N[The pass context carries the deadline]
    K -->|yes| O[No budget applied: a Ready environment cannot time out]
    N --> P[Run the phases in order]
    O --> P
    P --> Q{Phase returned an error?}
    Q -->|yes| R[Degraded with reason phase/check, or PhaseFailed when the phase names no check, RequeueAfter 2m, nil error]
    Q -->|no| S{Result.Done?}
    S -->|no| T[Progressing true and Ready false with reason phase/check, RequeueAfter is the smallest non-zero ask or 2m when none]
    S -->|yes and phases remain| P
    S -->|yes on the last phase| U[Ready true, Provisioned true, Progressing false, RequeueAfter 5m]
```

Two things to take from this. The loop **stops at the first phase that is not `Done`** — a phase that
is still converging makes every later phase's precondition unproven, so `vcenter` never runs while a
host is booting; that edge is the reason a reorder (say `fabric` before `vcenter`) would produce
"datacenter not found" noise instead of a wait. And **no vSphere failure is returned as an error**:
it becomes `Degraded` with reason `PhaseFailed`, or `<phase>/<check>` when the phase names the check
it failed, plus a 2-minute requeue, so controller-runtime logs one line instead of a stack trace. The
only returned error is a failed status patch.

Status is written once per pass, by `requeueAfter`, as a `MergeFrom` patch against `statusBase`:
nothing retries inside a reconcile and a concurrent spec write cannot conflict with it.

The watch is gated on `metadata.generation` (`predicate.GenerationChangedPredicate`), not because the
controller ignores metadata — it does not — but because that status patch is an update to the watched
object. Ungated, every pass wakes the controller, which writes status, which wakes it again: a
converged environment re-ran the whole pipeline every ~10s instead of the `RequeueAfter 5m` on the last
edge of the diagram, and the requeue never fired at all. Drift is still corrected, by that requeue.

**What this does not do:** no next-poll time is persisted — `status.objects[].deadline` is never
written (design §14.3, §5.6). A restarted controller re-reads every CR from the informer, but the
interval it had planned is not restored; the only enforced budgets are `spec.timeoutSeconds` and the
teardown grace period.

## 2. Fabric steps

`internal/phase/fabric/fabric.go` `steps()`. The order is written once, as a slice, and both
reconcile and teardown read it.

```mermaid
flowchart TD
    S1[datacenters] --> S2[clusters]
    S2 --> S3[hosts: added to their cluster by IP address]
    S3 --> S4["host config: power policy, auto-start, HBA rescan, vMotion vmkernel, exit maintenance"]
    S4 --> S5[datastores: one VMFS volume per host]
    S5 --> S6[dvswitch]
    S6 --> S7[dvs host: join each host to the switch]
    S7 --> S8[portgroups]
    S8 --> S9[tags: zone and region]
    S9 --> S10[host groups: one DRS group per failure domain]
    S10 --> R[Topology counts written to status, Done true]
    S3 -.->|ErrNotReady| W[Requeue 30s, Done false, a wait not a failure]
    S4 -.->|ErrNotReady| W
    S1 -.->|any other error| E[Return the error, keeping the objects observed so far]
```

The exact order, as found in `steps()`:

```
datacenters → clusters → hosts → host config → datastores
            → dvswitch → dvs host → portgroups → tags → host groups
```

Three placements carry all the meaning, and reordering any of them breaks the phase in a way that
looks like a vSphere bug:

- **`host config` before `datastores`.** `host config` ends with `ensure.RescanHba`. A freshly added
  nested ESXi can be missing its disk inventory, and the datastore step has nothing to format until
  that rescan has run. Swap them and `datastores` fails on "no device to format".
- **`dvs host` after `dvswitch`, before `portgroups`.** A portgroup is only reachable from a host that
  is a member of the switch it is on; put `portgroups` before `dvs host` and the portgroup is created
  but unverifiable.
- **`hosts` before everything that names a host.** `datastores`, `dvs host` and `host groups` all
  look hosts up by IP.

`ErrNotReady` (host still connecting, no DHCP lease, no address yet) is the one error that does not
degrade the environment: it returns `Done: false` and a 30-second requeue, which shows up as
`Progressing` with reason `fabric`. Everything else fails the environment with the step's name in the
message.

**What this does not do:** `spec.datastoreSharing` is validated and ignored — one VMFS datastore per
host regardless. There is no NFS anywhere in the code despite design §8. Tags are created in the
nested vCenter but `tags` teardown is a no-op.

## 3. Conditions

`internal/controller/phase.go`, `nestedenvironment_controller.go`, `api/v1alpha1`.

```mermaid
stateDiagram-v2
    [*] --> Progressing: CR created and the finalizer added
    Progressing --> Ready: every phase reports Done
    Ready --> Progressing: a later pass reports a phase not Done
    Progressing --> Degraded: phase error, InvalidSpec, or Timeout
    Ready --> Degraded: a later pass returns a phase error
    Degraded --> Progressing: the next pass reaches a phase that is not Done
    Degraded --> Ready: the next pass has every phase Done
    [*] --> Degraded: first pass with a spec that does not derive
    Progressing --> Terminating: deletionTimestamp set
    Ready --> Terminating: deletionTimestamp set
    Degraded --> Terminating: deletionTimestamp set
    Terminating --> DeletingBlocked: a Delete call errors inside the 30m grace
    DeletingBlocked --> [*]: grace expired, or a later teardown succeeds
    Terminating --> [*]: every Delete returned nil, finalizer removed
    note right of Ready
        Provisioned=True is written with Ready and never removed, so the timeout cannot re-arm
    end note
```

The condition set is exactly three plus the latch, and the reasons are mechanical:

| Condition | Written by | Reason | Message |
|---|---|---|---|
| `Progressing=True` | phase not `Done`, first one only | `reasonOf`: `<phase>` when the phase names no check, `<phase>/<check>` when it does | the phase's own sentence, else "`<phase>` is converging" |
| `Ready=True`, `Provisioned=True`, `Progressing=False` | all phases `Done` | `Provisioned` | "environment is ready" / "provisioned at least once" |
| `Degraded=True`, `Progressing=False`, `Ready=False` | phase error, `Derive` error, deadline | `<phase>/<check>`, `PhaseFailed` when the phase names nothing, `InvalidSpec`, `Timeout` | the phase's sentence, else "`<phase>`: `<err>`" |
| `Degraded`/`Ready`/`Progressing` during deletion | teardown blocked | `DeletingBlocked` | the failing `Delete` call |

`Provisioned` is the sticky one: it is set on the first successful pass and never set false, and the
timeout check reads it **or** `Ready` before applying `spec.timeoutSeconds`. That is why a vCenter
blip cannot re-arm the budget and then fire `Timeout` on a healthy environment. `Degraded` is removed
on every non-error path, so it never lingers past the failure it describes.

`api/v1alpha1` also declares `Provisioning`, `WaitingForGuestIP`, `WaitingForVCenterAPI` and
`AuthFailed`. **No code path emits them**; see `docs/api.md`.

## 4. Teardown

`finalize` in `nestedenvironment_controller.go`, `Delete` in each phase, `DeleteStep` in
`internal/phase/fabric/vsphere.go`.

```mermaid
flowchart TD
    A[deletionTimestamp set on the CR] --> B{finalizer present?}
    B -->|no| Z[Return, the object is already gone]
    B -->|yes| C[Phases deleted in reverse slice order]
    C --> D[fabric: DeleteStep in reverse steps order]
    D --> E[vcenter: destroy the appliance VM]
    E --> F[vms: destroy host VMs, newest first]
    F --> G[preflight: no-op]
    G --> H[Remove finalizer and teardown-deadline annotation]
    H --> I[The CR is deleted]
    D -->|first error stops the loop| B2{teardown-deadline annotation present?}
    E -->|error| B2
    F -->|error| B2
    B2 -->|no| B3[Stamp the annotation and patch]
    B3 --> B5
    B2 -->|yes| B4{more than 30m since it was stamped?}
    B4 -->|no| B5[Degraded DeletingBlocked, requeue 2m]
    B4 -->|yes| H
```

The fabric half is `steps()` backwards, which is why `Delete` iterates the same slice in reverse
rather than keeping a second list:

```
host groups → tags (no-op) → portgroups → dvs host → dvswitch
           → datastores (no-op) → host config (no-op) → hosts → clusters → datacenters
```

Two orderings matter. **Datacenters last and hosts before clusters**: destroying a datacenter while
its clusters exist fails with `ResourceInUse`, and the finalizer would then hold for the whole grace
period. And **fabric before the VMs**: the fabric objects live inside the *nested* vCenter, so they
can only be removed while it is still running. The appliance VM is destroyed before the host VMs
because the appliance is a guest of the hosts: destroying the hosts first would take it down with
them, mid-flight.

The grace period is bounded by an annotation, not by memory: the first blocked pass stamps
`nested.openshift.io/teardown-deadline`, and once 30 minutes have passed since then the finalizer is
removed anyway. The CR disappears and the sweep owns what is left.

**What this does not do:** the rule design §8 states — "delete VCSA and ESXi VMs, then the fabric" —
is the reverse of what the code does, for the reason above. The sweep that takes over reclaims VMs
only; fabric objects in an unreachable nested vCenter are abandoned rather than deleted (they go with
the vCenter). Design §14.7's "poll an in-flight clone task to completion before deleting" is not
implemented: teardown deletes by name and does not ask whether a task is still running.

## 5. Sweep gates

`internal/controller/sweep.go`. This is the safety-critical part: it is the only code that destroys
something whose `NestedEnvironment` no longer exists.

```mermaid
flowchart TD
    T[Timer fires every sweep-interval] --> G0{interval and namespace both set?}
    G0 -->|no| OFF[The sweep stays off: the gates need one namespace]
    G0 -->|yes| L1[List NestedEnvironments in the namespace]
    L1 --> SEC[Get the sweep credential Secret from configuration]
    SEC --> L2[Its key set is the inventory: one entry per vCenter to scan]
    L2 --> SCAN[Connect per vCenter, list datacenters, list VMs in each nested folder]
    SCAN --> OK{Every target scannable?}
    OK -->|no| K0[Destroy nothing this pass and report what could not be read]
    OK -->|yes| A{The VM carries an owner annotation?}
    A -->|no| K1[Leave it alone: nothing proves we created it]
    A -->|yes| G1{An environment in this namespace has that owner name?}
    G1 -->|yes| K2[Leave it: the environment is live]
    G1 -->|no| G2{Do all that owner's VMs record one job namespace?}
    G2 -->|no| K3[Skip the owner: an unknown namespace is not an absent one]
    G2 -->|yes| G3{Does that Namespace still exist?}
    G3 -->|yes| K4[Leave it: the job is still running]
    G3 -->|no| DESTROY[Power off and destroy each of that owner's VMs]
```

Both gates have to fail before anything is destroyed, and **every uncertain answer fails closed**:
no owner annotation, no `nested.openshift.io/job-namespace` annotation, two VMs disagreeing on the
namespace, or a Namespace that cannot be read all mean "leave it alone". The namespace is read from
the VM, never inferred from the environment name — the owner name says nothing about which CI job
owns it. Gate decisions are made once per owner, before any destroy, so a four-host environment is
one decision rather than four. The capacity-manager `Lease` is not consulted: it is provenance, not a
gate.

There is a gate before the gates, and it is the strict one: **the pass destroys nothing unless every
scan target was read**. Inventory comes from the sweep credential Secret — its
`<vcenter>.username` key set is the blast radius, one connect per vCenter, then every datacenter, then
the `nested` folder in each (a datacenter without that folder is inventory we never touched, skipped
quietly). A credential gap, an unreachable vCenter, an unreadable datacenter list or a Namespace that
cannot be read is recorded in `Swept.Unreachable` and aborts the destruction phase: a skipped target
hides half of a split-owner's VMs, and destroying the visible half takes down an environment still in
use. The Namespace check is the one cluster-scoped RBAC grant this operator holds (`get` on
`namespaces`), so without that grant the sweep reclaims nothing and reports it on every pass instead
of looking healthy.

**What this does not do:** the sweep never touches fabric objects, only VMs. A VM created before the
job-namespace annotation existed records nothing, so it is never swept — it needs a human.

## 6. Ownership model

`internal/vsphere/vm/vm.go`, `internal/phase/{vms,vcenter}/provider.go`, `sweep.go`.

```mermaid
flowchart TD
    C[Clone of a host, or the appliance OVF deploy] --> ANN["VM config.annotation lines: nested.openshift.io/owner=NAME, nested.openshift.io/job-namespace=NS (and the lease name, as provenance)"]
    ANN --> REQ[RequireOwner at teardown: owner must equal metadata.name or the VM is not destroyed]
    ANN --> SWP[Sweep reads owner and job namespace: the environment and the job that made it]
    ANN --> COL[Clone onto an existing name: a different owner is a collision, not an adoption]
    N[Names derived from spec and metadata.name] --> FAB[Fabric teardown deletes datacenters, clusters, hosts, dvswitch, portgroups and host groups by name]
    FAB --> GAP[No owner annotation is written or read on fabric objects]
```

The two channels exist for two different questions:

| Marker | Written on | Read by | Answers |
|---|---|---|---|
| `nested.openshift.io/owner` | the VM's `config.annotation`, one `key=value` line | `RequireOwner` (hosts, appliance), `OwnershipOf` (sweep), `CloneFromTemplate` (collision check) | "did this environment create this VM?" |
| `nested.openshift.io/job-namespace` | the same annotation, from the CR's `nested.openshift.io/job-namespace` label | `OwnershipOf` (sweep only) | "which CI job made this, and is its namespace still there?" |
| `nested.openshift.io/lease` | the same annotation, from `spec.lease.name` | nothing | provenance: which lease was handed over |

**A name match is not proof of ownership.** The VM name is caller-supplied (`spec.hosts[].name`), CI
reuses `CLUSTER_NAME` between jobs, and an unannotated VM in the same folder may belong to another
job that is provisioning right now. That is why `DeleteHost` looks the annotation up and refuses a
mismatch instead of deleting, and why `CloneFromTemplate` treats an existing name with a foreign
owner as an error rather than adopting it.

**What this does not do:** design §5.3 and §8 say the owner marker is a *label* on **every** vSphere
object, and that teardown must never delete an object without it. The code writes a VM config
*annotation*, on VMs only, and fabric teardown deletes by derived name with no ownership check at all
— `DeleteScope.OwnerLabel` is plumbed through to every `Delete` and read by none of them. Fabric
objects are protected by being inside the nested vCenter and by being named from the spec, not by the
owner marker.

## Where design and code disagree

| Design says | Code does | Described here as |
|---|---|---|
| §8 teardown: VMs first, then the DVS, datastores, hosts, clusters, datacenters | fabric objects first (through the still-running nested vCenter), then the appliance VM, then the host VMs | §4, the code |
| §5.3/§8: `nested.openshift.io/owner` **label** on every object, teardown refuses unlabelled objects | VM `config.annotation` only; fabric deletes by name; `OwnerLabel` unread | §6, the code |
| §5.6/§14.3: per-object wait deadlines stamped in `status.objects[].deadline` | waits are `RequeueAfter` plus a per-object condition; no deadline field is written | §3, the code |
| §5.5: a per-vCenter semaphore | one cached connection per vCenter with `singleflight`; `TooManyTasks` is handled by requeueing | §"The process" |
| §14.7: the finalizer polls an in-flight task before deleting | deletes by name, asks nothing about running tasks | §4 |
| §14.8: a circuit breaker on a shared credential | each environment backs off on its own 2-minute requeue | §1 |
| §8: unmount NFS shares, delete tags | no NFS code; `tags` teardown is a no-op | §2 |

`docs/api.md` "Not implemented" is the field-level companion to this table; `docs/design.md` remains
the statement of intent.

## See also

- `docs/api.md` — the fields, conditions and per-object types as implemented.
- `docs/developing.md` — build, test, and the three steps between this and a first real environment.
- `docs/design.md` — the design and the production-failure list (§14).
