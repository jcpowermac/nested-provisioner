# Host list and sizing in the CR — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** let the CR declare the nested ESXi hosts by name, assign each to a failure domain, and give
them CPU/memory/disk sizes, instead of deriving the count from a per-domain multiplier and the sizes
from the capacity Lease.

**Architecture:** `spec.hosts[]` (name, failureDomain, optional per-host sizing) plus one shared
`spec.sizing`. `platform.Derive` stops inventing `<env>-<index>` names and carries each host's
effective sizing; the vms phase stops dividing `lease.vcpus`/`lease.memory`; the fabric datastore step
identifies its disk by that host's `diskGiB`. The Lease keeps supplying placement only (datacenter,
cluster, datastore, networks) and whether the environment may deploy at all.

**Tech Stack:** Go 1.27.4, controller-runtime v0.19.7, govmomi v0.56.2, controller-gen (CRD +
deepcopy), `api_lint_types`.

**Spec:** `docs/design.md` §13.3 (API, the spec block this changes) and §5.3 (naming/ownership).

## Global Constraints

- API group `nested.openshift.io`, version `v1alpha1`, kind `NestedEnvironment`.
- Every field `+optional`/`+required` with godoc; no booleans; `int32` not `int`; string enums not
  booleans; no `phase`; conditions `[]metav1.Condition`.
- `api_lint_types api/v1alpha1` must report zero errors after any API change.
- `make manifests generate` must leave `git diff --exit-code config api` empty.
- `go build ./...`, `go vet ./...`, `go test ./... -count=1` must pass before every commit.
- `gofmt -l api cmd internal pkg` must print nothing.
- One commit per task, subject `M0: <what>`, body naming the design section and the checks actually run.
- Per AGENTS.md: `spec` stays immutable (`XValidation self == oldSelf`), so a live environment is
  recreated, not patched. Hosts are still owned by label (`nested.openshift.io/owner=<env>`), never by
  a name prefix; a host name owned by another environment must still fail loudly.

## Review Focus

- **Two hosts in one failure domain with different sizes** — must deploy at their own sizes, not one
  shared value, and must not confuse the datastore disk selection (per-host `diskGiB`).
- **A failure domain with no hosts** — must be a validation error naming the domain, not a cluster that
  silently never gets a host.
- **A host naming a failure domain that does not exist** — validation error naming both sides.
- **A host name another environment owns** — the existing refusal (`exists and is owned by X`) must
  still fire; the CR must not be able to adopt it.
- **Disk size smaller than the appliance's boot disks** — schema `Minimum=20` must reject it, because
  the datastore step identifies the data disk by size.

---

### Task 1: API — `spec.hosts`, `spec.sizing`, drop `hostsPerFailureDomain`

**Files:**
- Modify: `api/v1alpha1/nestedenvironment_types.go`
- Modify: `api/v1alpha1/nestedenvironment_types_test.go`
- Modify: `docs/design.md` (§13.3 spec block and its defect table)
- Regenerate: `config/crd/bases/nested.openshift.io_nestedenvironments.yaml`, `api/v1alpha1/zz_generated.deepcopy.go`

**Interfaces (exact):**

```go
// Sizing is the hardware of one nested ESXi host.
type Sizing struct {
	// +required
	// +kubebuilder:validation:Minimum=1
	CPUs int32 `json:"cpus"`
	// +required
	// +kubebuilder:validation:Minimum=2048
	MemoryMiB int32 `json:"memoryMiB"`
	// +required
	// +kubebuilder:validation:Minimum=20
	DiskGiB int32 `json:"diskGiB"`
}

// Host is one nested ESXi host.
type Host struct {
	// +required
	Name string `json:"name"`
	// +required
	FailureDomain string `json:"failureDomain"`
	// +optional
	Sizing *Sizing `json:"sizing,omitempty"`
}
```

`NestedEnvironmentSpec` gains `Sizing Sizing` (`json:"sizing"`, `+required`) and
`Hosts []Host` (`json:"hosts"`, `+required`, `+kubebuilder:validation:MinItems=1`,
`+listType=map`, `+listMapKey=name`); `HostsPerFailureDomain *int32` is deleted.
`nestedenvironment_types_test.go` replaces its `HostsPerFailureDomain` fixtures with one `Sizing` and
a `Hosts` list.

- [ ] Write the failing test: extend `nestedenvironment_types_test.go` with a table case asserting a
      spec with `hosts: [{name, failureDomain}]` and a `sizing` block round-trips, and that a host with
      `sizing` overrides the shared one.
- [ ] Run `go test ./api/... -count=1` and confirm it fails to compile (field missing).
- [ ] Add `Sizing` and `Host`, add both spec fields, delete `HostsPerFailureDomain`.
- [ ] Run `make manifests generate`, then `go build ./...` and fix compile fallout in non-test files
      only enough for the build (test fixtures are Task 2's job).
- [ ] Run `api_lint_types api/v1alpha1` — zero errors.
- [ ] Run `go test ./api/... -count=1` — passes.
- [ ] Update `docs/design.md` §13.3: replace `hostsPerFailureDomain` in the spec block with `sizing`
      and `hosts`, and add a line to the defect table for why sizing moved out of the Lease.
- [ ] Commit: `M0: declare hosts and their sizing in the CR` (body: §13.3; checks run).

### Task 2: `platform` — derive topology from explicit hosts, add the meaning checks

**Files:**
- Modify: `internal/platform/topology.go`
- Modify: `internal/platform/topology_test.go`

**Interfaces (exact):**

```go
// Topology keeps: Environment, VCenterVM, Datacenters, Clusters, Hosts,
// FailureDomains, Networks, and the unexported lookup maps.
// Changed: HostsPerFailureDomain is removed; SizingFor is added.
func (t *Topology) SizingFor(host string) v1alpha1.Sizing
```

`Derive` builds `Hosts` from `spec.Hosts` in CR order, fills `hostsByFD`/`fdByHost` from each host's
`FailureDomain`, and stores the effective sizing (host override else `spec.Sizing`) in a
`map[string]v1alpha1.Sizing`. `Datacenters`/`Clusters`/`Networks` derivation is unchanged.

`Validate` gains, in this order, with messages naming the field:
- `spec.hosts` empty → `hosts: at least one host is required`.
- a host naming a failure domain that is not declared →
  `hosts[i].failureDomain "<x>" is not one of failureDomains`.
- a declared failure domain with no host →
  `failureDomains[j].name "<x>" has no hosts`.
- a host whose effective sizing has a non-positive field → names the host and the field.

- [ ] Write the failing tests in `topology_test.go`: explicit host names are preserved in CR order;
      `SizingFor` returns the override for one host and the shared value for another; the four
      validation errors above (table of invalid specs → expected message substring).
- [ ] Run `go test ./internal/platform/ -count=1` — fails.
- [ ] Implement `Derive`/`Validate`/`SizingFor`; delete `HostsPerFailureDomain`.
- [ ] Run `go test ./internal/platform/ -count=1` — passes.
- [ ] Commit: `M0: derive the topology from the CR's host list` (body: §5.3 naming, §13.3; checks run).

### Task 3: vms phase — deploy at the CR's sizing

**Files:**
- Modify: `internal/phase/vms/provider.go`
- Modify: `internal/phase/vms/vms.go`
- Modify: `internal/phase/vms/provider_test.go`, `internal/phase/vms/vms_test.go`
- Modify: `internal/controller/nestedenvironment_controller_test.go` (its fixtures still set the removed
  field; the reconciler code itself does not change)

**Interfaces (exact):**

```go
// CloneSpecFor now takes the host's sizing from the topology:
func CloneSpecFor(env *v1alpha1.NestedEnvironment, top *platform.Topology, target vsphere.Target,
	host string, folder string) (vm.CloneSpec, error)
```

`CloneSpecFor` reads `top.SizingFor(host)`; `CPUs`, `CoresPerSocket`, `MemoryMiB`, `DiskBytes` come
from it. `hostSizing` and `leaseCapacity` are deleted: the Lease no longer decides size. The vms phase
passes `top` (it already has it) and no `Sizing`.

- [ ] Write the failing test: two hosts in one failure domain, one overriding `sizing`; assert the two
      `CloneSpec`s carry their own CPU/memory/disk values.
- [ ] Run `go test ./internal/phase/vms/ -count=1` — fails.
- [ ] Implement; delete `hostSizing`, `leaseCapacity`, and the `Sizing`-parameter threading.
- [ ] Run `go test ./internal/phase/vms/ -count=1` — passes, including the existing lease-placeholder
      tests (lease still supplies datacenter/cluster/datastore/networks).
- [ ] Commit: `M0: size hosts from the CR instead of the lease` (body: §13.3, §14; checks run).

### Task 4: fabric — the datastore disk is that host's configured size

**Files:**
- Modify: `internal/phase/fabric/plan.go`, `internal/phase/fabric/vsphere.go`
- Modify: `internal/phase/fabric/plan_test.go`, `internal/phase/fabric/fabric_test.go`,
  `internal/phase/vcenter/vcenter_test.go` (fixtures still set the removed field; no logic change)
- Modify: `internal/platform/topology.go` (only if a sizing accessor is still missing)

`DatastorePlans` gains each host's disk size on `DatastorePlan` (`DiskBytes int64`), sourced from
`top.SizingFor(host)`. `EnsureDatastores` passes `MinimumSizeBytes: plan.DiskBytes` instead of
`platform.DataDiskGiB * 1024 * 1024 * 1024`. `platform.DataDiskGiB` is deleted (no remaining users).

- [ ] Write the failing test in `plan_test.go`: two hosts with different `diskGiB` produce plans whose
      `DiskBytes` differ and match.
- [ ] Run `go test ./internal/phase/fabric/ -count=1` — fails.
- [ ] Implement; delete `platform.DataDiskGiB` and its comment.
- [ ] Run `go test ./... -count=1`, `go vet ./...`, `gofmt -l` — clean.
- [ ] Commit: `M0: size each host's datastore disk from the CR` (body: §13.3, Appendix A row 8; checks run).

### Task 5: redeploy and prove it on the leased vCenter

Not a commit of its own; this is the verification gate for Tasks 1-4 (operator-side only).

- [ ] `oc apply -f config/crd/bases/nested.openshift.io_nestedenvironments.yaml`
- [ ] Rebuild the image (`oc start-build nested-provisioner --from-dir=. --follow`), then
      `oc set image` **and** `oc rollout restart` (the same `:latest` tag does not restart the pod).
- [ ] Delete and recreate `np-test-1` with an explicit `hosts`/`sizing` spec: 2 hosts, one per failure
      domain, and confirm in the nested vCenter that each host's VM has the requested vCPU/memory and
      a data disk of `diskGiB`.
- [ ] Confirm `status.objects` names the hosts from the CR, and `Ready=True` with zero errors.
- [ ] Report the observed sizes; if any disagree with the CR, that is a bug in Tasks 3-4, not a
      cluster problem.
