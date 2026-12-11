# M4 (appliance certificates) + M5 (GC sweep) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or
> superpowers:executing-plans. Steps use checkbox (`- [ ]`) syntax.

**Goal:** publish the nested vCenter's trusted CA bundle in `status.vcenter.caCert` (M4), and reclaim a
nested environment whose CR is gone but whose vSphere objects survived (M5).

**Architecture:** M4 is an HTTP fetch + zip parse inside the existing `vcenter` phase — no guest
operations, because the reference (`nested-ova-ansible/getcerts.yml`) downloads
`https://<vcenter>/certs/download.zip` and publishes the `certs/lin/*.0` files as
`additional_ca_cert.pem`; it never installs into a guest. M5 is a periodic `manager.Runnable` that
selects owner-annotated VMs in the leased datacenter whose `NestedEnvironment` **and** `Lease` are both
gone, and destroys them. §14.6 is the constraint: never delete by label alone.

**Tech Stack:** Go 1.27.4, controller-runtime v0.19.7, govmomi v0.56.2, `archive/zip`, `httptest`.

**Spec:** `docs/design.md` §5.6 (guest interaction and waits), §8 (teardown order), §14.5/§14.6
(finalizer deadline and sweep safety), Appendix A rows 22–23 and milestone M4/M5.

## Global Constraints

- `go build ./...`, `go vet ./...`, `go test ./... -count=1`, `gofmt -l api cmd internal pkg` clean.
- No SSH, no guest credential path (§5.6).
- A reconcile must not block: waits are `RequeueAfter` with a deadline on the object's status entry.
- Never delete an object from the `Lease`, and never one whose owner does not match (§8).
- The sweep runs only when the CR **and** its Lease are gone or expired — never on the label alone.

---

### Task 1: CA bundle fetch (M4)

**Files:** create `internal/vsphere/vcenter/certs.go` + `certs_test.go`; modify
`internal/phase/vcenter/provider.go`.

- `func FetchCABundle(ctx context.Context, baseURL string, client *http.Client) (string, error)`:
  GET `<base>/certs/download.zip`, parse with `archive/zip`, take entries matching `certs/lin/*`,
  concatenate their contents (sorted by name, newline-separated) into one PEM bundle. Non-200, an empty
  archive and a bundle with no certificates are errors naming what was missing.
- The URL is the vCenter address the phase already knows; the connection is unauthenticated and the
  certificate is not yet trusted, so the client skips verification — the bundle *is* the trust anchor.
- Test with `httptest.NewTLSServer` serving a zip built in the test: assert every `certs/lin/*.0` is in
  the bundle, order is stable, and that a 500 / an empty zip / a zip without `certs/lin` each fail with
  a message naming the problem.
- [ ] write the failing tests, [ ] implement, [ ] `go test ./internal/vsphere/vcenter/ -count=1`,
      [ ] prove one test fails with the implementation removed.

### Task 2: wire it into the vcenter phase (M4)

Once the authenticated API probe succeeds (the CA regenerates during first boot, so an earlier read is
the wrong certificate), fetch the bundle and set `status.vcenter.caCert`. A failure is a wait, not a
fault: `RequeueAfter` with the reason naming it.

- [ ] test: the phase sets `CACert` from the fetch, and a fetch error requeues instead of failing,
- [ ] live check: the PEM in `status.vcenter.caCert` matches the bundle the nested vCenter serves.

### Task 3: GC sweep (M5)

**Files:** create `internal/controller/sweep.go` + `sweep_test.go`; modify `cmd/main.go` (a
`--sweep-interval` flag, default 30m, 0 disables) and `deploy.yaml` (arg + RBAC if needed).

- Select candidates: every `NestedEnvironment` name is read from the cache; then VMs in the leased
  datacenter whose `nested.openshift.io/owner` annotation names an environment **that no longer exists**,
  and whose `Lease` (by the same name convention) is gone or expired. Both gates must pass.
- Destroy with `vm.Destroy` (powers off first). Report what could not be reached; never abort the sweep
  for one object.
- The sweep needs a vCenter connection per distinct lease/datacenter; reuse `vsphere.Cache`.
- Tests with the fake client + vcsim: an orphan whose CR and Lease are gone is destroyed; one whose CR
  still exists is left alone; one whose Lease is unexpired is left alone; an unannotated VM is never
  touched.
- [ ] failing tests, [ ] implement, [ ] `go test ./internal/controller/ -count=1`, [ ] prove each
      safety case fails when its gate is removed.

### Task 4: verify and commit

- [x] rebuild, `oc rollout restart`, `np-test-1` stays `Ready` with `status.vcenter.caCert` populated — done: byte-identical to the served bundle
- [x] a deliberately abandoned environment: instead of a 40-minute deploy, three VMs were planted in the
      leased datacenter with the operator's own annotations — absent lease (destroyed), live lease (survived),
      no lease annotation (survived). One sweep pass exercised all three gates on real vSphere
- [x] commit M4 and M5 separately with the checks actually run.
