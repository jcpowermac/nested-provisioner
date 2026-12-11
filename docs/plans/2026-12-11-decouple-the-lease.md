# Decouple the operator from the Lease

> **For agentic workers:** REQUIRED SUB-SKILL: superpowers:subagent-driven-development or executing-plans.

**Goal:** the `NestedEnvironment` is the source of truth for where it is provisioned. The Lease becomes
provenance only: a recorded reference to the lease the operator was handed, read by nothing in the data
path.

**Why:** the operator must work outside vsphere-capacity-manager. Today `vsphere.Resolve` reads the
Lease for the server, datacenter, cluster, datastore and networks, and `resolve.go` hard-codes
`vspherecapacitymanager.splat.io/v1`. A lease-shaped dependency in the placement path is the coupling
to remove; the lease's existence must not determine what gets built.

**Spec:** `docs/design.md` §13.3 (API), §5.2 (packages), §8 (teardown), §14.6 (GC safety).

## Global Constraints

- `go build ./...`, `go vet ./...`, `go test ./... -count=1`, `gofmt -l api cmd internal pkg` clean.
- `api_lint_types api/v1alpha1` 0 errors; `make manifests generate` stable on a second run.
- A reconcile must not block; waits stay `RequeueAfter` with a named reason.
- Never delete an object the operator does not own; the sweep stays fail-closed (§14.6).

## The model

```yaml
spec:
  deploymentTarget:            # REQUIRED, and the whole truth about placement
    server: vcenter-130.ci.ibmc.devcluster.openshift.com
    datacenter: wldn-130-DC
    computeCluster: wldn-130-cl01
    datastore: wldn-130-cl01-vsan01
    networks: [ci-vlan-981]    # order matters: NIC mapping is positional
  credentialsSecret: {name: nested-vcenter}   # required; keys "<server>.username"/"<server>.password"
  lease:                       # OPTIONAL, PROVENANCE ONLY
    name: lease-nested-test    # recorded so a human can trace which lease was handed over
    namespace: vsphere-infra-helpers
  failureDomains: ...          # unchanged: inventory created INSIDE the nested vCenter
```

- `deploymentTarget` is required and every field in it is required. It is no longer a narrowing.
- `spec.lease` is optional. It is written to `status` so the provenance survives, and **read by
  nothing**: not for placement, not for capacity, not for credentials, not for gating.
- `status.leaseExpiry` is deleted: the operator no longer resolves a lease, so it cannot know an expiry,
  and the field was never written anyway (`docs/api.md` records that drift).

## Tasks

### Task 1: API — required `deploymentTarget`, optional provenance `lease`

- `DeploymentTarget` fields all `+required` (`Networks` `MinItems=1`, `+listType=set` stays).
- `NestedEnvironmentSpec.DeploymentTarget` becomes a value (`DeploymentTarget`), not a pointer.
- `LeaseReference` gains no fields; `spec.lease` stays `+optional`. Godoc says provenance only.
- Delete `status.leaseExpiry`; add `status.leaseRef *LeaseReference` (optional, written when the spec
  has one) so the record is visible where a human looks.
- Regenerate; update `docs/api.md` and `examples/nestedenvironment.yaml` (the example must dry-run).

### Task 2: resolve — no lease in the data path

- Delete `LeasePlacement`, `leasePlacementFor`, `LeaseGVK`, the `vspherecapacitymanager` GVK, and every
  `unstructured` lease read. `ResolveFor` becomes: spec → credentials (`CredentialKey(server)`) →
  `Target`.
- `ErrLeasePending` and its handling disappear; an environment without a lease is normal, not pending.
- The `Target` is built entirely from `spec.deploymentTarget`.

### Task 3: preflight — check the target, not a grant

- Replace the lease checks with: the vCenter answers and authenticates; the named **datacenter**,
  **compute cluster**, **datastore** and **networks** exist, each reported by path
  (`DatacenterMissing`, `ClusterMissing`, `DatastoreMissing`, `NetworkMissing`).
- Reasons `DeploymentTargetMismatch`/`HostingNotGranted`/`LeaseInvalid`/`LeasePending` are deleted
  (nothing can mismatch a grant that no longer exists).

### Task 4: sweep — gate on the CR and the owning namespace, never on a lease

- The sweep must not list or read leases. Gate: an owner is swept only when (a) no `NestedEnvironment`
  of that name exists, **and** (b) the namespace the VMs record as their job namespace is gone.
- Record that namespace on every VM at creation as a third annotation beside owner and lease:
  `nested.openshift.io/job-namespace=<the CR's nested.openshift.io/job-namespace label>`. A VM without
  it is not sweepable (fail closed), which is the same rule as the lease annotation today.
- Keep `Swept.Destroyed/Unreachable/Skipped`; a skipped target or an unreadable namespace means
  **destroy nothing that pass**, as agreed after review.
- Update the three tests that build leases for the sweep; delete the lease fixtures.

### Task 5: docs and verification

- `docs/design.md`: §13.3 spec block, the "Lease is placement only" wording becomes "the Lease is
  recorded provenance; the CR is the truth", §14.6 sweep gate, Appendix A rows that name the lease.
- `docs/architecture.md`: the pipeline diagram loses the lease step; the sweep diagram gates on the
  namespace.
- Live: apply the CRD, recreate `np-test-1` with a `deploymentTarget` and **no** `lease`, confirm it
  reaches `Ready`; then add a `lease` to a second environment and confirm it is recorded in status and
  changes nothing else.
