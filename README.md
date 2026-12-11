# nested-provisioner

A Kubernetes operator that provisions **nested vSphere environments** — the ESXi hosts and vCenter
that OpenShift CI (and anyone else) needs in order to test against vSphere without a physical lab.

One `NestedEnvironment` object describes the environment. A controller on the vSphere build cluster
creates it, reports its progress in `.status`, and tears it down when the object is deleted.

**Status: implemented and unit-tested, not yet run against a real vCenter.** The three things that
still stand between this and a first real environment are operational, and `docs/developing.md` says
what they are. See [`docs/design.md`](docs/design.md) for the design,
[`docs/developing.md`](docs/developing.md) for how to build, test and run it, and
[`AGENTS.md`](AGENTS.md) for the conventions.

## How it works

```yaml
apiVersion: nested.openshift.io/v1alpha1
kind: NestedEnvironment
metadata:
  name: my-cluster-abc123          # CLUSTER_NAME; the CR's own name, used to label what it creates
  namespace: vsphere-infra-helpers
spec:
  lease: {name: my-lease}          # the vsphere-capacity-manager Lease it is scoped to
  credentialsSecret: {name: nested-vcenter}
  media:
    esxi:    {ovfURL: "http://ova-host/ESXi.ova",    version: "7.0u3q"}
    vcenter: {ovfURL: "http://ova-host/VCSA.ova",    version: "8.0u2c"}
  sizing: {cpus: 8, memoryMiB: 32768, diskGiB: 1024}
  hosts:
    - {name: my-cluster-abc123-1, failureDomain: zone-1}
  failureDomains:
    - name: zone-1
      datacenter: cidatacenter-nested-0
      cluster: cicluster-nested-0
      networks: ["VM Network"]
status:
  conditions: [{type: Ready, status: "True"}]
  vcenter: {address: "10.0.0.9", caCert: "-----BEGIN CERTIFICATE-----..."}
```

`spec` is the whole request and it is **immutable**: to change a running environment, delete it and
create another. The fields worth knowing:

| Field | Required | Meaning |
|---|---|---|
| `lease.name` | yes | the `vsphere-capacity-manager` `Lease` this environment is scoped to. Everything created is validated against it, so a request naming a datacenter outside the lease is rejected rather than executed |
| `credentialsSecret` | yes | a Secret in the same namespace with keys `username` and `password` for the hosting vCenter, shaped like cloud-provider-vSphere's |
| `media.esxi` / `media.vcenter` | yes | the OVF each component is deployed from, with its version. The version→URL mapping is the caller's business; the object records what actually ran |
| `sizing` | yes | `cpus`, `memoryMiB`, `diskGiB` for every nested host: its CPU and memory, and the size of the VMFS data disk the fabric step creates. `diskGiB` must exceed the ESXi appliance's own boot disks, because the datastore step identifies the data disk by size |
| `hosts[]` | yes | `name` (the host's VM name in the nested inventory, a DNS-1123 label) and `failureDomain`, plus an optional per-host `sizing` override. Every failure domain needs at least one host |
| `failureDomains[]` | yes | `name` (the zone name), `datacenter` and `cluster` it is placed in, and `networks`. Several failure domains may share one datacenter and cluster |
| `vcenter.domain` / `.deploymentOption` | no | SSO domain (default `vsphere.local`) and appliance size (default `tiny`) |
| `timeoutSeconds` | no (default 5400) | the whole-environment budget. A caller should wait longer than this |

A CI step only has to create the object and wait:

```sh
oc create -f nested-environment.yaml
oc wait --for=condition=Ready nestedenv/my-cluster-abc123 -n vsphere-infra-helpers --timeout=60m
```

Then read what happened from the object, not from a log:

```sh
oc get nestedenv my-cluster-abc123 -n vsphere-infra-helpers          # READY / REASON columns
oc get nestedenv my-cluster-abc123 -n vsphere-infra-helpers -o yaml  # conditions, objects, vcenter
```

`Degraded` carries a reason that names the failing phase, and `.status.objects` lists every vSphere
object with its own conditions — "stuck on host 2" is visible there rather than inferred. The two
values the installer needs are `.status.vcenter.address` and `.status.vcenter.caCert`. A real
environment takes 20-40 minutes, most of it the appliance booting and the hosts connecting.

Teardown is the deletion. A finalizer removes the objects in reverse order, and a bounded grace period
hands anything unreachable to a label sweep, so a dead vCenter cannot wedge a namespace.

## The controller

The reconciler runs ordered phases and never blocks: anything still converging becomes a condition and
a requeue.

| Phase | What it converges |
|---|---|
| `preflight` | the inputs, each check with its own timeout and status reason: both OVA URLs answer (4xx fails, 5xx retries), the hosting vCenter answers and authenticates, and the lease's datacenter, cluster, datastore and networks exist |
| `vms` | the nested ESXi hosts, in parallel, from the ESXi OVF: hardware v21, nested virtualisation, high shares, data disk, adapters, guest tools and address |
| `vcenter` | the vCenter appliance from its OVF with the full vApp property set, then its API, then its CA certificate |
| `fabric` | the nested vCenter's own configuration: datacenters, clusters and resource pools, hosts, VMFS datastores, the distributed switch, portgroups, zone/region tags, DRS host groups |

Each phase reports the objects it owns in `.status.objects`, and `Ready` only becomes true when all of
them converged. `Degraded` carries a reason CI can triage from.

## Design decisions worth knowing

- **No CLI, no state file.** The object is the request; names are derived from `CLUSTER_NAME` and
  ownership is a `nested.openshift.io/owner` label plus the finalizer. Nothing is reconstructed from a
  saved tree.
- **The lease is authority.** Every mutation is validated against the referenced `Lease`; a request
  naming a datacenter outside it is rejected rather than executed.
- **Credentials are a Secret**, shaped the way cloud-provider-vSphere shapes them: keys `username` and
  `password`, named from configuration, written by hand, re-read on failure.
- **The CR lives in a persistent namespace** (`vsphere-infra-helpers`), never a `ci-op-*` namespace:
  those are TTL-reaped, and teardown would go with them.

`docs/design.md` §14 lists the ten production failure modes the code defends against, each with the
mechanism that defends it.

## Documentation

| Document | Read it for |
|---|---|
| [`docs/api.md`](docs/api.md) | the `NestedEnvironment` API: every spec field with its validation and default, the status shape, the condition types and reasons, and the rules the schema cannot express |
| [`examples/nestedenvironment.yaml`](examples/nestedenvironment.yaml) | a complete, valid environment with every field commented, plus the Secret it needs |
| [`docs/architecture.md`](docs/architecture.md) | how a reconcile runs: the phase pipeline, the fabric step order, the condition state machine, teardown, the sweep gates and the ownership model, as diagrams |
| [`docs/developing.md`](docs/developing.md) | building, testing, and running against a leased vCenter |
| [`docs/design.md`](docs/design.md) | why it is built this way, including the options rejected |
| [`docs/handoff.md`](docs/handoff.md) | the current state of the work and what is not done |

## Repository layout

```
api/v1alpha1/               NestedEnvironment types (generated deepcopy, CRD)
cmd/                        the manager
internal/controller/        the reconciler: phases, conditions, finalizer
internal/phase/preflight|vms|vcenter|fabric/   the ordered phases
internal/vsphere/           connection, session cache, lease/Secret resolution, TLS
internal/vsphere/ensure/    idempotent Ensure*/Delete* per vSphere object
internal/vsphere/vm/        clone, OVF deploy, disks, power, guest address
config/                     generated CRD, RBAC, kustomize
deploy.yaml                 what runs on the build cluster
```

## Testing

```sh
make test        # go test ./... -count=1 -race
make manifests generate
```

The suite needs no cluster and no vCenter: `govmomi`'s simulator (`vcsim`) runs in-process for the
vSphere calls it can model, and the calls it cannot (VMFS formatting, vAPI tags) are written against
narrow interfaces with unit-tested logic behind them. `docs/design.md` §9 records exactly which
operations the simulator covers and which need a leased environment.

## Licence

Apache License 2.0 — see [`LICENSE`](LICENSE). Every Go file carries the header from
`hack/boilerplate.go.txt`, which is what `make manifests generate` stamps into generated code, so the
licence cannot drift per-file. Contributions are accepted under the same licence.

Patterns were taken from `cluster-api-provider-vsphere` and `vm-operator`, both
Apache-2.0, so there is no licence incompatibility to reconcile.
