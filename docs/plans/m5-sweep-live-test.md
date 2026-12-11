# M5 — live test of the lease-free GC sweep

Status: ready to run.

## Why

The sweep (`internal/controller/sweep.go`, `docs/design.md` §14.5/§14.6) reclaims nested VMs whose
`NestedEnvironment` is gone. Until last session it learned which vCenters to scan from the `Lease`;
it now takes that inventory from the keys of the credential Secret (`vsphere.ServersIn`). `sweep_test.go`
covers the gates against a fake client. Nothing has ever watched the real code, against a real vCenter,
delete a real orphan.

Two live unknowns:

1. **Discovery** — does the pass find the right vCenter from the Secret's `<server>.username` keys?
2. **Judgement** — does it destroy the orphan and only the orphan?

## What is asserted

| Probe | Annotation | Expected |
|---|---|---|
| A `np-sweep-probe-a` | owner=`np-sweep-probe`, job-namespace=`ci-op-dead00` (absent) | **destroyed** |
| B `np-sweep-probe-b` | owner=`np-live-2` (live CR), job-namespace=`ci-op-dead00` | survives, gate 1 |
| C `np-sweep-probe-c` | owner=`np-sweep-probe-c`, no job-namespace | survives, gate 2 unproven → `Skipped` |

Plus: with a bogus `.username` key added to the Secret, the pass must log
`not sweeping anything this pass` and destroy nothing — that is the proof the key set really is the
sweep's blast radius.

Owner is the gate's unit, so C must not share A's owner name: one owner with one VM missing the
annotation makes `candidateJobNamespace` fail closed for every VM of that owner.

## Environment

- cluster: `jcallen3-vmc`, namespace `vsphere-infra-helpers`
- hosting vCenter `vcenter-130.ci.ibmc.devcluster.openshift.com` = `10.93.76.50` (DNS does not resolve
  from the laptop), datacenter `wldn-130-DC`, sweep folder `<dc>/vm/nested`
- credentials: Secret `nested-vcenter`, keys `<server>.username` / `<server>.password`
- baseline inventory: `np-live-2`, `np-live-2-1`, `np-live-2-vcenter` — none of these may be touched

## Steps

1. `oc patch deploy nested-provisioner -n $NS --type=json -p='[{"op":"replace","path":"/spec/template/spec/containers/0/args","value":["--max-concurrent-reconciles=8","--sweep-interval=2m"]}]'`
2. Plant A, B, C with `govc vm.create -annotation ...`, powered on (exercises `Destroy`'s power-off).
3. Wait one pass (`≤ 3m`). Read the log:
   - `destroyed orphaned nested VM` naming `np-sweep-probe-a` with `server` + `datacenter`
   - `not sweeping one owner` naming `np-sweep-probe-c`
   - nothing naming `np-live-2`
4. Re-list the folder: A gone, B and C present, `np-live-2*` untouched.
5. Add `bogus.invalid.username`/`.password` to the Secret; wait one pass; expect
   `not sweeping anything this pass` and A's replacement, if any, surviving. Remove the keys.
6. Cleanup: destroy B and C with govc, restore `--sweep-interval=30m`, confirm the folder is back to
   the baseline three.

## Results — run 2026-12-11

The first two passes proved nothing: the sweep ran once and then went silent. It was two production
bugs, both found by this test and both fixed.

### Bug 1 — the sweep hung forever on the first namespace lookup

A goroutine dump (`kill -QUIT 1` in the pod) showed the pass parked 7 minutes in
`cache.(*multiNamespaceCache).Get → informerCache.Get → Informers.Get → WaitForCacheSync`:

```
controller.(*Sweeper).jobNamespaceExists(..., {0x…, 0xc})   # "ci-op-dead00", 12 bytes
```

`jobNamespaceExists` reads a cluster-scoped `Namespace` through the manager's cache, which is scoped
to `vsphere-infra-helpers` (`cache.Options.DefaultNamespaces`). That read waits for an informer that
can never sync. Pass 1 finished, pass 2 blocked at the second gate, and every later pass stayed silent
— the sweep was effectively switched off in production, always failing closed, which is why nobody
noticed.

Fix: `Sweeper.Client` is now a `client.Reader` wired to `mgr.GetAPIReader()` (`cmd/main.go`). The gates
want the current state of the API anyway; a cached list may still show a deleted CR.

### Bug 2 — the deployed RBAC had no namespace read

`deploy.yaml` already carried `ClusterRole/nested-provisioner-namespace-reader` (get on namespaces)
and its binding; the cluster only had the namespaced `Role`. `oc auth can-i get namespaces --as=…`
returned `no`, so the second gate could not be answered at all. Applied the two objects from
`deploy.yaml`; the same check now returns `yes`.

### Passing evidence, after rebuilding with the fix (`sha256:984f7126…`)

| What | Log / result |
|---|---|
| A destroyed | `destroyed orphaned nested VM {"owner": "np-sweep-probe", "vm": "np-sweep-probe-a", "jobNamespace": "ci-op-dead00", "server": "vcenter-130…", "datacenter": "wldn-130-DC"}` — powered on, so the power-off path ran |
| B survived | no log line, still in the folder: gate 1 (`np-live-2` is a live environment) |
| C survived | `not sweeping one owner: its job namespace is unknown … {"owner": "np-sweep-probe-c", "reason": "np-sweep-probe-c does not record a job namespace"}` |
| `np-live-2*` untouched | both VMs present in every listing; CR still `Ready` |
| Discovery = Secret keys | with `bogus.invalid.username` added: `cannot reach vCenter {"server": "bogus.invalid"}` then `not sweeping anything this pass`, **nothing destroyed** |
| Recovery | bogus key removed, replacement A2 destroyed on the next pass (`16:48:07Z`) |
| Passes keep running | passes observed at 16:42, 16:44, 16:48 — Bug 1 is gone |

Cleanup: probes B and C destroyed with govc, `--sweep-interval` back to `30m`, the Secret back to its
one vCenter key pair, folder back to `np-live-2` and `np-live-2-vcenter`.

### Not covered by this run

- the `ServersIn` "password with no username" branch (logged, not exercised)
- a VM whose destroy fails mid-pass

## Observed, not fixed

`np-live-2` reconciles continuously: `step started`/`step finished` for the full step list every ~2s
while `Ready=True`. It made the log noisy enough to hide the sweep, and it re-runs every vCenter step
(the fabric, DVS and host steps) against an already-converged environment. Worth its own
investigation — no `RequeueAfter` visible at this level.

## Failure modes that would matter

- A survives → the sweep still cannot see the vCenter from the Secret. Compare with `sweep_test.go`.
- B or an `np-live-2*` VM destroyed → the gates are wrong in production. Stop and roll back.
- Step 5 sweeps anyway → the pass is not scoped by the Secret; discovery is wrong.
