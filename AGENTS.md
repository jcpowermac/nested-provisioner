# AGENTS.md

Guidance for coding agents working in this repository.

## What this is

A Kubernetes operator (`NestedEnvironment`) that replaces
[`openshift-eng/nested-ova-ansible`](https://github.com/openshift-eng/nested-ova-ansible): it provisions
the nested ESXi hosts and vCenter that OpenShift CI's vSphere jobs run against.

**There is no CLI.** The only surface is the `NestedEnvironment` object. Do not add `up`/`down`/`status`
verbs, a `cmd/nested-provisioner` main, or anything that runs provisioning in a Prow pod.

## Read first

| File | Why |
|---|---|
| `docs/design.md` | the design; §13.3 is the API and §14 is the production-failure list. It is the source of truth — if code and design disagree, say so rather than silently picking one |
| `docs/plans/` | the current milestone plan; work task-by-task, one commit per task |
| `../nested-ova-ansible/` | the implementation being replaced. Messy, but the behavioural reference for every task in `docs/design.md` Appendix A |
| `../release/ci-operator/step-registry/ipi/conf/vsphere/{nested,check/vcm}/` | how CI requests this and how it requests a `Lease` |

## Licence

Apache-2.0 (`LICENSE`). Every Go file starts with the header in `hack/boilerplate.go.txt`; that file is
also what `make manifests generate` stamps into generated code, so change the header there once rather
than editing files by hand. New files get the same header.

## Conventions

- **API group** `nested.openshift.io`, version `v1alpha1`, kind `NestedEnvironment`, short name `nestedenv`.
- API types follow the `api-design` skill: `+optional`/`+required` on every field, godoc per field,
  `int32` not `int`, string enums not booleans, `[]metav1.Condition` on a status subresource, no `phase`
  field. **Run `api_lint_types api/v1alpha1` before every commit that touches the API.**
- Object labels use the `nested.openshift.io/` prefix (`owner`, `job-namespace`). Ownership is by label
  plus finalizer; nothing is tracked in a state file.
- The CR lives in the controller's namespace (`vsphere-infra-helpers` today), **never** a `ci-op-*`
  namespace — those are TTL-reaped and would take teardown with them.
- Never delete a leased object (datacenter, cluster, datastore, network from the `Lease`) and never
  touch an object that does not carry your owner label.
- Reconciles must not block: return `RequeueAfter` and record progress in `.status`, never sleep.

## Commands

```sh
make manifests generate   # CRD, RBAC, deepcopy via controller-gen
make test                 # go test ./...
make build                # build the manager (cmd/main.go)
go build ./...
oc apply -f deploy.yaml   # install on a cluster
```

## Reference repositories (local checkouts)

- `../vm-operator` — the only file worth copying is `pkg/util/vsphere/client/client.go` (govmomi +
  `pkg/log` only). Its other vSphere packages import `vmopv1`/net-operator/nsx; do not copy them.
- `../cluster-api-provider-vsphere` — reference for clone/device changes, power ops, finder helpers.
- `../vsphere-capacity-manager` — owns the `Lease` this operator consumes; `config/crd/bases/` is the
  namespaced `Lease` schema.
- `../vsphere-capacity-manager-vcenter-ctrl` — the closest existing implementation of lease-scoped GC
  (`internal/controller/lease_controller.go`) and of deploying an operator to the build cluster
  (`deploy.yaml`, GitHub Actions → quay).
- `../govmomi/simulator` — what `vcsim` can and cannot simulate; `docs/design.md` §9 has the matrix.

## Commits

One commit per plan task. Subject: `M0: <what>`. Body: which design section it implements, and the
verification actually run (`go test ./...`, `api_lint_types`, `make manifests`). Do not claim a check
you did not run.
