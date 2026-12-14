# Handoff — state of the operator

Written 2026-12-11, at the end of a session that decoupled the operator from the Lease, fixed the
teardown path, and documented the API. Read this before touching anything.

## Update — same day, a later session

`main` is at `526d42c`, pushed; build, vet, `go test ./... -count=1`, gofmt and
`api_lint_types api/v1alpha1` clean. Everything below still holds except where this section says so.

**The sweep was dead in production, and now is not.** Two bugs, both found by actually running it
(`docs/plans/m5-sweep-live-test.md`): the second gate read a cluster-scoped `Namespace` through the
namespace-scoped manager cache and blocked forever in `WaitForCacheSync`, so no pass after the first
ever ran; and the deployed RBAC had no `get` on namespaces, which `deploy.yaml` already declared. Both
fixed. The lease-free inventory, the gates and the fail-closed abort are now verified live.

**A Ready environment no longer reconciles itself every 10 seconds.** Every pass wrote
`status.lastSyncTime`, and an ungated watch turned that write into a new reconcile, so the 5-minute
`RequeueAfter` never fired. The watch is now `GenerationChangedPredicate`-gated and the pass cadence is
5m (measured). Drift correction still happens by that requeue.

**Hardware version.** The hosts were deployed at `vmx-14` and asked to become `vmx-21` — the constant
from the Ansible — on every pass, forever. Three findings: `Reconfigure` does not carry
`config.version` (vCenter accepts it and leaves the version; `UpgradeVM` is the API for it), the
cluster's own default on `wldn-130-cl01` is `vmx-22`, and nested virtualisation is
`config.nestedHVEnabled`, not the Ansible's `vhv.enable` extraConfig, which the hypervisor folds into
the flag and drops. A fresh deploy now comes up at the cluster's version; a running host keeps 14
until it is powered off, because an upgrade needs the VM off.

**Confirmed, and it changes the API story.** `NestedEnvironmentSpec` already carries a CEL rule making
the whole spec immutable, so no in-place edit of sizing, hosts or networks reaches the controller, and
`status` records the target it built (`status.deploymentTarget`) to refuse a recreated CR that names a
different inventory. A prune step for hosts removed from `spec.hosts` was written, then reverted: it
guards a state the API refuses to create (`a15eb54` is the code if that ever changes).

Two things this session saw but did not fix: a host's hardware version is never upgraded while it is
powered on (by design, above), and deleting a CR mid-provisioning waits for the in-flight OVF transfer
to finish (~10 minutes) before teardown starts.

## Update — 2026-12-14, the idempotency audit session

`main` was at `4872665`; this session branched `adopt-unowned-clone` (an unowned clone left by a crash
is now adopted and re-annotated instead of wedging the environment) and `audit-fixes` (everything
below). Build, vet, `go test ./...`, gofmt and `api_lint_types api/v1alpha1` clean; CRD regenerated.

- **Restart no longer strands a Progressing environment** (§14.3): `status.objects[].deadline` is
  now written every waiting pass and cleared on convergence, and `SetupWithManager` attaches a startup
  source that re-lists and enqueues every non-Ready environment once the cache syncs.
- **The CA bundle must hold still across two passes before Ready** (row 11): a certificate regenerated
  during first boot can no longer be published as final. Costs one extra 30s poll per provision.
- **Row 13 was already done** — `configureCluster` sets everything the Ansible set; it was untested,
  which is what the appendix read as "not tuned". `TestClusterConfigSpecMatchesTheAnsible` now pins it.
- **Row 19 was already done** — `8b4a206` fixed the DVS host join; the appendix said "disabled". Both
  rows, the `ovfURL` content-library claim, the `networks` order promises (`listType: set` → `atomic`,
  because the NIC mapping is positional) and the four never-produced reason constants are corrected.
- **NFS is planned** (`docs/plans/2026-12-14-nfs-shared-datastore.md`): the CRD change is Task 1. The
  release step ships `USING_NESTED_SHARED_DATASTORE=false` until it lands.
- **The CI step exists**: `../release` worktree `../release-nested-operator`, branch
  `nested-provisioner-operator-step`, commits `4bfb965b12c` — conf + deprovision steps on
  `upi-installer` (no splat-maintained image), not executed anywhere yet.

## Where the code is

`main` at `5aceae3`, pushed. Build, `go vet`, `go test ./... -count=1`, `gofmt` and
`api_lint_types api/v1alpha1` are all clean; the CRD and deepcopy are drift-free.

```sh
cd ~/Development/nested-provisioner
make test                        # go test ./... -count=1 -race
make manifests generate          # then `git diff --exit-code config api` must be empty
```

Six commits from this session, in order:

| Commit | What |
|---|---|
| `80f6ce8` | converge against the leased vCenter: device ops (`AddDevice`, no `FileOperation` on resize), vApp properties split by `userConfigurable`, cluster created plain then HA/DRS configured, host thumbprint (colon-separated), resource pools by name, VMFS by device path, `ErrNotReady` requeues, status keeps what a pass observed |
| `7294d0f` | `spec.hosts[]` + `spec.sizing` replace `hostsPerFailureDomain` |
| `7b5ac2e` | `platform` derives from the CR's host list; vms sizes each host from it |
| `eb0ce1f` | per-host datastore disk; destroy paths pinned to the leased datacenter, `RequireOwner` |
| `08efa3c`→`e57a386` | row 15 (power policy/auto-start/HBA rescan), row 17 (vMotion, maintenance exit), DVS version upgrade |
| `8b413bd` | CA bundle in `status.vcenter.caCert` (M4) |
| `3cad38d` | GC sweep (M5) |
| `a81c8ab` | preflight phase + logging rework |
| `91655c8` | `docs/api.md`, `examples/`, `docs/architecture.md` |
| `8fd829e`,`c6d97bb` | CI: govulncheck run directly, `check-latest`, `x/net` bump |
| `ec502a2` | credentials read per vCenter (`<server>.username`) |
| `c0e9b7d` | **the CR is the truth: `spec.deploymentTarget` required, `spec.lease` optional provenance** |
| `9b0c983` | tear down environments whose spec predates `deploymentTarget` |
| `8b4a206` | **stop hand-building the DVS product spec** — hosts can join |
| `5aceae3` | **teardown enters maintenance mode; one phase's failure no longer strands the VMs** |

## The API, and why it looks like that

```yaml
spec:
  deploymentTarget:            # REQUIRED, the whole truth about placement
    server: vcenter-130.ci.ibmc.devcluster.openshift.com
    datacenter: wldn-130-DC
    computeCluster: wldn-130-cl01
    datastore: wldn-130-cl01-vsan01
    networks: [ci-vlan-981]
  credentialsSecret: {name: nested-vcenter}   # keys "<server>.username" / "<server>.password"
  lease: {name: lease-nested-test}            # OPTIONAL, provenance only -> status.leaseRef
  sizing: {cpus: 16, memoryMiB: 65536, diskGiB: 1024}
  hosts: [{name: np-live-2-1, failureDomain: zone-1}]
  failureDomains: [{name: zone-1, datacenter: cidatacenter-nested-0, cluster: cicluster-nested-0, networks: [ci-vlan-981]}]
  media: {esxi: {...}, vcenter: {...}}
  timeoutSeconds: 28800
```

- **The Lease is gone from the data path.** No `LeaseGVK`, no `LeasePlacement`, no `ErrLeasePending`,
  no `vspherecapacitymanager` import. `spec.lease` is optional and is written to `status.leaseRef` so a
  human can trace which lease was handed over; nothing reads it. An environment with no lease is normal.
- **`spec.failureDomains` is the inventory created INSIDE the nested vCenter**, never the placement.
  `spec.deploymentTarget` is where things are deployed. Mixing the two was the first deployment's bug.
- Credentials are per vCenter, keyed by `deploymentTarget.server`. A flat `username`/`password` no
  longer works — that is the shape the cluster's own `kube-system/vsphere-creds` uses.
- Documentation: `docs/api.md` (every field), `examples/nestedenvironment.yaml` (validated with
  `oc apply --dry-run=server`), `docs/architecture.md` (six diagrams, derived from the code).

## Verified live, and how

| Claim | Evidence |
|---|---|
| A **lease-free** environment provisions end to end | `np-live-2`, `deploymentTarget` only, no `lease`: `Ready=True`, all phases converged, host + VCSA + fabric objects |
| A **lease-free** environment tears down to nothing | `np-live-1` deleted through the operator: `np-live VMs remaining: 0`, no `teardown blocked` |
| Hosts are sized from the CR, per host | earlier environment: 16 vCPU/65536 MiB/1024 GiB and, with an override, 8/32768/512 — read back from vCenter |
| Host config applied | both hosts: `powerPolicy=static` (= high-performance), autostart enabled/delay 100/guestShutdown/heartbeat, `vmk0` selected for vMotion |
| CA bundle | `status.vcenter.caCert` byte-identical to what the nested vCenter serves |
| The sweep reclaims and refuses correctly | three planted VMs: absent lease → destroyed; live lease → survived; no lease annotation → survived ("lease is unknown") |
| CI | `Vulnerabilities` green on `1.27.5`; `Tests`/`Static checks` run on push |

## Monitoring the flow (do this, do not fire and forget)

```sh
export KUBECONFIG=~/.kube/jcallen3-vmc
NS=vsphere-infra-helpers

# 1. environment health
oc get nestedenv -n $NS
oc get nestedenv np-live-2 -n $NS -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason}: {.message}{"\n"}{end}'

# 2. what it thinks exists
oc get nestedenv np-live-2 -n $NS -o jsonpath='{range .status.objects[*]}{.kind}/{.name} {end}{"\n"}'

# 3. errors, and the step lines that replaced the stack traces
oc logs deploy/nested-provisioner -n $NS 2>&1 | grep -c '"error"'
oc logs deploy/nested-provisioner -n $NS 2>&1 | grep -E '"step": "[^"]+"' | tail -20

# 4. sweep behaviour (every 30m): what it skipped and why
oc logs deploy/nested-provisioner -n $NS 2>&1 | grep -E "not sweeping|destroyed orphaned"

# 5. the only truth about leftovers: list the VMs, do not trust a delete call
#    (see the trap below — a failed destroy task still returns a task object)
```

## Open work

- **The sweep's lease-free inventory has test coverage only.** It now discovers vCenters from the
  credential Secret's `<server>.username` keys; nothing has been deliberately abandoned since that
  landed, so its live path is unproven. Plant a VM with owner + `job-namespace` annotations whose
  namespace does not exist and watch one pass reclaim it.
- **`np-live-2` is left `Ready` as the working proof.** Delete it when you no longer need it, and check
  the VM count afterwards.
- **M3 remainder**: NFS mounts (optional), the CA re-read after first boot (row 11).
- **M6, the CI step**: `commands.sh` that creates the CR and waits, and the step-registry reference in
  `../release`. Nothing there has been touched.
- **Ten API godoc drifts**, found while writing `docs/api.md` and deliberately not fixed because several
  need a decision: `status.leaseExpiry` and `status.objects[].deadline` are documented and never written;
  reasons `Provisioning`, `WaitingForGuestIP`, `WaitingForVCenterAPI`, `AuthFailed` are declared and
  produced by nothing; `media.*.ovfURL` advertises a content-library path that `validateOVF` rejects;
  `hosts`/`networks` promise an order their `listType` cannot guarantee; `topology.clusters` counts per
  failure domain, not distinct clusters.
- **Portgroups on DVS 8.0.3** may need `DefaultPortConfig` with static binding and elastic allocation
  (govmomi #2119). Host join works without it; a portgroup that misbehaves on 8.0.3 is the next suspect.

## Traps worth remembering

- **`oc set image` with the same `:latest` tag does not restart the pod.** Always
  `oc rollout restart deploy/nested-provisioner -n vsphere-infra-helpers` after a build, and check the
  pod's `imageID` digest matches the build.
- **A running old pod recreates what you delete.** To force a genuine recreate (a DVS, for instance),
  scale the controller to 0, delete the object, then scale back to 1. Otherwise the new code "creates"
  nothing and you debug a switch the old code built.
- **`task.Wait` returns an error — never discard it.** `_ = t.Wait(ctx)` after `Destroy` on a
  powered-on VM prints success while nothing was destroyed. Power off first, check every wait, and
  verify deletion by re-listing.
- **A one-off diagnostic program must not be trusted either.** This session "deleted" three VMs three
  times before a re-listing showed them still present.
- **`pkill -f <name>` in an ssh command kills the ssh shell.** Use `pkill -x`.
- **DVS creation:** send no `ProductInfo` (or only `Version`); a hand-built one yields a switch with
  `build="00000"` that refuses hosts with `spec.vmwareSetting`. That fault means "switch is malformed or
  too old", not "bad host spec".
- **Removing a host from a cluster needs maintenance mode**, or the teardown blocks with "operation is
  not allowed in the current state".
- **The nested registry is `emptyDir`**: the image is lost if the registry pod restarts. Rebuild with
  `oc start-build nested-provisioner --from-dir=.`.
- **`deploy.yaml` carries the upstream quay image**; after every `oc apply -f deploy.yaml` you must
  `oc set image` again, then `oc rollout restart`.
- The hosting vCenter's DNS name does not resolve from the laptop any more; use `10.93.76.50`, or
  resolve it from inside the cluster (`oc debug node/... -- chroot /host getent hosts <name>`).
