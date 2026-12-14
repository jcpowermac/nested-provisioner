# NFS shared datastore (Appendix A row 16) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or
> superpowers:executing-plans. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** mount the shared NFS datastore (`dsnested`) on every nested ESXi host, so a
`datastoreSharing: "Shared"` environment matches what the Ansible provisioned and the CI default flow
(`USING_NESTED_SHARED_DATASTORE=true`) works without the per-host-datastore workaround the release
step currently ships.

**Why a CRD change is unavoidable:** the Ansible hard-codes the export (`group_vars/all.yml`
`vc_nfs_shares`: server `161.26.99.159`, path `/DSW02SEV2284482_22/data01`, type `nfs41`) and mounts it
on every host (`create_datastore.yml:55-64`). The operator has nowhere to learn the server and path
from — the CR must name them. `spec.datastoreSharing` already exists but is validated only; this gives
it something to point at.

**Architecture:** one new `Ensure*` in the fabric phase, next to `EnsureVmfsDatastore`, using the
creator-interface pattern the VMFS path already has (`VMFSCreator` → `NasCreator`). The mount goes
host by host through `HostDatastoreSystem.CreateNasDatastore` (what `vmware_host_datastore` does), not
through vCenter, so it works while hosts are still being added. A host's mount is found by datastore
name first — the same find-first rule every other ensure follows. Teardown unmounts by name, but only
datastores this environment created; the NFS export itself is never touched (the leased-object rule,
design §8).

**Tech Stack:** Go 1.27.4, controller-runtime v0.19.7, govmomi v0.56.2
(`vim25/types.HostNasVolumeConfig`), `api_lint_types api/v1alpha1`.

**Spec:** `docs/design.md` Appendix A row 16; §13.3 (API rules); `nested-ova-ansible/create_datastore.yml:55-64`
and `group_vars/all.yml:24-30` (the reference).

## Global Constraints

- `go build ./...`, `go vet ./...`, `go test ./... -count=1`, `gofmt -l .` clean;
  `make manifests generate` leaves `config`/`api` drift-free; `api_lint_types api/v1alpha1` clean.
- API types follow the `api-design` skill: `+optional`/`+required` on every field, godoc per field,
  `int32` not `int`, string enums not booleans.
- A reconcile must not block: a host whose mount is not visible yet is `ErrNotReady`, requeued.
- Never delete a datastore whose owner does not match, and never touch the NFS export itself.

---

### Task 1: the API

**Files:** `api/v1alpha1/nestedenvironment_types.go` (+ deepcopy via `make generate`).

Add, beside `datastoreSharing`:

```go
// sharedDatastore names the datastore the failure domains share when
// datastoreSharing is "Shared": one NFS export, mounted on every nested host.
// When it is absent, "Shared" behaves as "Dedicated" does today — the
// failure domains use the per-host VMFS datastores.
// +optional
SharedDatastore *SharedDatastoreSpec `json:"sharedDatastore,omitempty"`

// SharedDatastoreSpec describes the shared datastore to mount on every host.
type SharedDatastoreSpec struct {
	// nfs is the NFS export to mount. It is the only shared datastore kind
	// the reference provisioner creates.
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
	// +kubebuilder:validation:Pattern=`^/.*`
	Path string `json:"path"`

	// type is the NFS protocol version. The reference mounts nfs41.
	// +optional
	// +kubebuilder:validation:Enum:="nfs3";"nfs41"
	// +kubebuilder:default:="nfs41"
	Type string `json:"type,omitempty"`

	// access is whether the mount is ReadOnly or ReadWrite. The reference's
	// `nfs_ro` variable is never passed to its module (create_datastore.yml:55-64),
	// so its mounts are read-write; the field exists because the export it
	// names is advertised as read-only and a mismatch there is worth seeing.
	// +optional
	// +kubebuilder:validation:Enum:="ReadOnly";"ReadWrite"
	// +kubebuilder:default:="ReadWrite"
	Access string `json:"access,omitempty"`
}
```

- [ ] write the failing round-trip test in `nestedenvironment_types_test.go` (camelCase
      `sharedDatastore`, `nfs`, defaults applied), [ ] implement, [ ] `make manifests generate`,
      [ ] `api_lint_types api/v1alpha1` clean.

### Task 2: `ensure.EnsureNfsDatastore`

**Files:** `internal/vsphere/ensure/datastore.go` (or a new `nfs.go`) + tests.

- `NasCreator` interface, mirroring `VMFSCreator`: `Datastores(ctx)`, `CreateNas(ctx, spec)` — backed
  by `HostDatastoreSystem.CreateNasDatastore` with `HostNasVolumeConfig{RemoteHost, RemotePath, Type}`
  (`readOnly` maps from `Access`). The real creator is built from a `*object.HostSystem`.
- `EnsureNfsDatastore(ctx, creator, spec) (bool, error)`: find-first by name across the host's
  datastores; a name match is done, whoever mounted it (the same "already a host? then nothing to add"
  rule as `EnsureHost`); missing → create. Validate `Server`/`Path` before touching anything.
- Tests with a fake creator: creates when absent, no-op when present by name, refuses empty
  server/path. vcsim models `CreateNasDatastore` only partially, so the fake is the unit boundary and
  the live check is Task 5.
- [ ] failing tests, [ ] implement, [ ] `go test ./internal/vsphere/ensure/ -count=1`.

### Task 3: fabric wiring and teardown

**Files:** `internal/phase/fabric/plan.go`, `vsphere.go`, `fabric.go`; `internal/vsphere/ensure/delete.go`
if datastores are not unmounted yet.

- `SharedDatastorePlans(top, addresses, spec.SharedDatastore)` — one plan per host, all pointing at
  the same export; empty (no step) when the spec is absent or `datastoreSharing` is `"Dedicated"`.
- A `"shared datastore"` step after `"datastores"` in `steps()`, converging per host, and reporting
  one `ObservedObject{Kind: "Datastore", Name: "<the export's datastore name>"}` only once every
  host has it mounted — `status.objects` is a map keyed by kind+name, so per-host entries would
  collide; a host still connecting is `ErrNotReady`, not a failure.
- Delete: unmount by name on every host. A datastore carries no owner annotation to check, so the
  name is what proves ownership: it is derived from the spec, which is immutable. The export itself
  is never touched (design §8: nothing outside this environment's own objects is ever modified).
- [ ] failing phase tests (plan derivation, step order, teardown unmount), [ ] implement,
      [ ] `go test ./internal/phase/fabric/ -count=1`.

### Task 4: the CI step

**Files:** `../release` worktree `nested-operator` branch (already created):
`ipi-conf-vsphere-nested-operator-commands.sh` + its ref.

- Add `NFS_SERVER`/`NFS_PATH`/`NFS_TYPE` env (defaults = the Ansible's `vc_nfs_shares`), write
  `spec.sharedDatastore` from them, and flip `USING_NESTED_SHARED_DATASTORE` back to default `"true"`
  — the operator can now provide what that path assumes.

### Task 5: live verification (closes row 16's remaining residuals)

- A leased run mounts `dsnested` on every host; `oc get nestedenv -o yaml` reports it; the install
  with `USING_NESTED_SHARED_DATASTORE=true` places VMs on it.
- While there, close row 16's other half the same way: watch one VMFS format happen live
  (`esxcli storage filesystem list` after the step) and the post-format HBA rescan, which vcsim
  cannot exercise.
- [ ] record the evidence in `docs/design.md` Appendix A row 16 and in the handoff.
