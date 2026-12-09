# M0 — Operator Skeleton Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** a deployed `NestedEnvironment` controller on the vSphere build cluster that takes a CR to
`Ready` and back to gone, with the API frozen and linted, before any vSphere code exists.

**Architecture:** controller-runtime manager (`cmd/operator`) reconciling a namespaced
`NestedEnvironment` in a persistent namespace. All vCenter work is behind a `Phase` interface so M0
ships one no-op phase; the reconciler owns conditions, the finalizer and requeue. Tests use the
controller-runtime fake client (no envtest binaries needed in M0) plus vcsim once vSphere code lands.

**Tech Stack:** Go 1.25, controller-runtime v0.19.x (matches k8s 1.31 = OCP 4.18),
`k8s.io/apimachinery` for `metav1.Condition`, operator-sdk `go/v4` scaffold (no OLM/scorecard plugins).

**Spec:** `docs/design.md` — §13.3 (API), §13.4 (reconcile), §13.6 (tenancy), §13.7 (migration),
§14 (production defences), §5.2 (package layout), §10 M0.

## Global Constraints

- Module: `github.com/jcpowermac/nested-provisioner`. Apache-2.0.
- **One main:** `cmd/operator`. No CLI, no `up`/`down`/`status` verbs.
- API group `nested.openshift.io`, version `v1alpha1`, kind `NestedEnvironment`, short name `nestedenv`.
- Every field has `+optional`/`+required` and godoc; no booleans; no bare `int`; no `phase` field;
  conditions are `[]metav1.Condition`. `api_lint_types` must report zero errors on `api/v1alpha1`.
- CRs live in the controller's namespace, never a `ci-op-*` namespace (§13.3).
- `go test ./...` and `go build ./...` must pass before every commit; one commit per task.

## Review Focus

- **Second reconcile of an unchanged CR** — must be a no-op, not a duplicate create or a lost condition.
- **`oc delete` before the first reconcile finished** — finalizer must return and the object must go.
- **Controller restart with a `Progressing` CR** — must resume, not sit until resync.
- **Simultaneous reconcile of two CRs** — no shared mutable state, no cross-CR object names.
- **A CR whose `spec` is edited** — rejected by immutability validation, not silently applied.

---

### Task 1: Scaffold + API types

**Files:**
- Create (generated): `PROJECT`, `Makefile`, `config/**`, `hack/**`, `.golangci.yml`, `cmd/main.go`
- Create: `api/v1alpha1/{groupversion_info.go,doc.go,nestedenvironment_types.go,zz_generated.deepcopy.go}`
- Test: `api/v1alpha1/nestedenvironment_types_test.go`

**Interfaces:**
- Produces: `v1alpha1.NestedEnvironment{Spec NestedEnvironmentSpec; Status NestedEnvironmentStatus}`,
  `NestedEnvironmentList`, `AddToScheme`, condition types `ConditionReady|ConditionProgressing|ConditionDegraded`,
  reasons `ReasonWaitingForVCenterAPI|ReasonAuthFailed|ReasonTimeout|ReasonProvisioned`.
- Spec fields: `Lease LeaseReference`, `CredentialsSecret corev1.LocalObjectReference`,
  `VCenterVersion string`, `HostsPerFailureDomain *int32`, `DatastoreSharing string`,
  `TimeoutSeconds *int32`, `FailureDomains []FailureDomain{Name string; Networks []string}`.
- Status fields: `ObservedGeneration int64`, `LastSyncTime *metav1.Time`,
  `Conditions []metav1.Condition`, `Topology ObservedTopology{DC,Clusters,Hosts int32}`,
  `Objects []ObservedObject{Kind,Name,ID string; Deadline *metav1.Time; Conditions []metav1.Condition}`,
  `VCenter *ObservedVCenter{Server,Address,CACert string}`, `LeaseExpiry *metav1.Time`.

- [ ] **Step 1: Install the two tools** — `go install github.com/operator-framework/operator-sdk/cmd/operator-sdk@latest` and `go install sigs.k8s.io/controller-tools/cmd/controller-gen@latest`; both land in `$(go env GOPATH)/bin`.
- [ ] **Step 2: Scaffold** — `operator-sdk init --plugins=go/v4 --domain openshift.io --repo github.com/jcpowermac/nested-provisioner --skip-go-version-check`, then `operator-sdk create api --group nested --version v1alpha1 --kind NestedEnvironment --resource --controller --make`. Delete any `bundle/`, scorecard and webhook scaffolding it adds.
- [ ] **Step 3: Write the types** in `api/v1alpha1/nestedenvironment_types.go`, copying marker placement from the `api-design` skill's `references/templates.go`: type-level markers in their own comment block; `+kubebuilder:subresource:status`; `+kubebuilder:resource:shortName=nestedenv`; printer columns for `Ready`/`Reason`/`Age`; `+listType=map` on `Conditions` and `Objects`; `XValidation: self == oldSelf` on `spec` for immutability; `+kubebuilder:default` on `HostsPerFailureDomain` and `VCenterVersion`; `Enum` on `VCenterVersion`, `DatastoreSharing` and `ObservedObject.Kind`.
- [ ] **Step 4: Write the failing test** — round-trip a fully-populated `NestedEnvironment` through JSON and assert the tags are the camelCase names in §13.3 (`hostsPerFailureDomain`, `datastoreSharing`, `credentialsSecret`, `lastSyncTime`); assert `Spec` immutability marker presence by asserting the CRD YAML after generation contains `self == oldSelf`.
- [ ] **Step 5: Run** — `go test ./api/...` → FAIL; `make manifests generate`; `go test ./api/...` → PASS.
- [ ] **Step 6: Lint the API** — run `api_lint_types` on `api/v1alpha1`. Fix every error. Record in the commit message that it was run and clean.

### Task 2: Topology derivation

**Files:**
- Create: `internal/platform/topology.go`, `internal/platform/topology_test.go`

**Interfaces:**
- Produces: `platform.Topology(spec v1alpha1.NestedEnvironmentSpec) (Topology, error)`;
  `Topology{Datacenters, Clusters []string; HostNames []string; Networks []string}`;
  `platform.Validate(spec) error` (non-empty failure domains, ≥1 network each, `VCenterVersion` in {7,8}).

- [ ] **Step 1: Failing test** — two failure domains with `HostsPerFailureDomain=3` yields 6 host names
      `<clusterName>-1..6`; one failure domain yields 3; nil `HostsPerFailureDomain` defaults to 1;
      a failure domain with no networks is a `Validate` error.
- [ ] **Step 2:** `go test ./internal/platform/` → FAIL.
- [ ] **Step 3: Implement**: one datacenter and cluster per failure domain (names from §5.3 prefixes),
      host names derived from the environment name, no state.
- [ ] **Step 4:** `go test ./internal/platform/ -v` → PASS.

### Task 3: Reconciler with conditions and finalizer

**Files:**
- Create: `internal/controller/nestedenvironment_controller.go`, `internal/controller/phase.go`, `internal/controller/nestedenvironment_controller_test.go`

**Interfaces:**
- Produces: `Phase` interface per §5.2; `Reconciler{Client, Scheme, Phases []Phase, Clock}`;
  `Reconciler.Reconcile` sets `Progressing` while any phase reports `done=false`, `Ready` when all are
  done, `Degraded` on error with a reason; `finalizerName = "nested.openshift.io/finalizer"`.
- Consumes: Task 1 types, Task 2 topology validation.

- [ ] **Step 1: Failing test (fake client)** — create a CR with a stub phase that is done on first call;
      expect finalizer added, `Ready=True`, `ObservedGeneration == generation`, `LastSyncTime` set.
      Second test: phase returns `done=false, requeueAfter=30s` → `Progressing=True` and the result has
      `RequeueAfter == 30s`. Third: CR with deletionTimestamp and the finalizer → finalizer removed,
      object gone. Fourth: spec edit on an existing CR is rejected (immutability is CRD-level, so assert
      the generated CRD carries the rule rather than the reconciler enforcing it).
- [ ] **Step 2:** `go test ./internal/controller/` → FAIL.
- [ ] **Step 3: Implement** the reconciler: fetch, skip if `ObservedGeneration` matches and conditions
      are terminal, add finalizer, run phases in order, fold results into `status.objects[]`, patch
      status via the status subresource, requeue per phase.
- [ ] **Step 4:** `go test ./internal/controller/ -v` → PASS. Restart-resume case: build a CR with
      `Progressing` and a stale `LastSyncTime`, reconcile, assert it re-runs phases.

### Task 4: Manager wiring and the deployable

**Files:**
- Modify: `cmd/main.go` → move to `cmd/operator/main.go`; register the reconciler, `MaxConcurrentReconciles`
- Create: `deploy.yaml` (Namespace, CRD, ServiceAccount, Role, RoleBinding, Deployment)
- Create: `deploy_test.go` (parses `deploy.yaml`, asserts image carries a pinned tag, not `:latest` alone)

**Interfaces:**
- Consumes: Task 1, Task 3.
- Produces: a manifest that `oc apply -f deploy.yaml` installs on `vsphere02`.

- [ ] **Step 1: Failing test** — `deploy_test.go` asserts every `image:` in `deploy.yaml` has an
      explicit tag and that the Role grants only `get;list;watch;update;patch` on
      `nestedenvironments/status` plus `get` on `secrets`.
- [ ] **Step 2:** `go test ./...` → FAIL (no deploy.yaml).
- [ ] **Step 3: Implement** `deploy.yaml` and the manager wiring; Role is namespaced, no ClusterRole.
- [ ] **Step 4:** `go test ./... && go build ./... && make manifests` → PASS.

### Task 5: Docs

- [ ] **Step 1:** `docs/developing.md` — build, test, apply to a cluster, watch a CR reach `Ready`,
      delete it, where the logs go.
- [ ] **Step 2:** README "Status" line → "M0: operator skeleton, CRD and reconciler; no vSphere code yet".
- [ ] **Step 3:** Commit.
