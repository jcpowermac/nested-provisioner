# nested-provisioner

A Kubernetes operator that provisions **nested vSphere environments** — the ESXi hosts and vCenter
that OpenShift CI (and anyone else) needs in order to test against vSphere without a physical lab.

One `NestedEnvironment` object describes the environment. A controller on the vSphere build cluster
creates it, reports its progress in `.status`, and tears it down when the object is deleted.

**Status: M3 — the provisioning path is implemented and unit-tested; it has not yet run against a
real vCenter.** See [`docs/design.md`](docs/design.md) for the design,
[`docs/developing.md`](docs/developing.md) for how to build, test and run it, and
[`AGENTS.md`](AGENTS.md) for the conventions.

## How it works

```yaml
apiVersion: nested.openshift.io/v1alpha1
kind: NestedEnvironment
metadata:
  name: my-cluster-abc123          # CLUSTER_NAME; host names derive from it
  namespace: vsphere-infra-helpers
spec:
  lease: {name: my-lease}          # the vsphere-capacity-manager Lease it is scoped to
  credentialsSecret: {name: nested-vcenter}
  media:
    esxi:    {ovfURL: "http://ova-host/ESXi.ova",    version: "7.0u3q"}
    vcenter: {ovfURL: "http://ova-host/VCSA.ova",    version: "8.0u2c"}
  hostsPerFailureDomain: 2
  failureDomains:
    - name: zone-1
      datacenter: cidatacenter-nested-0
      cluster: cicluster-nested-0
      networks: ["VM Network"]
status:
  conditions: [{type: Ready, status: "True"}]
  vcenter: {address: "10.0.0.9", caCert: "-----BEGIN CERTIFICATE-----..."}
```

A CI step only has to create the object and wait:

```sh
oc create -f nested-environment.yaml
oc wait --for=condition=Ready nestedenv/my-cluster-abc123 -n vsphere-infra-helpers --timeout=60m
```

Teardown is the deletion. A finalizer removes the objects in reverse order, and a bounded grace period
hands anything unreachable to a label sweep, so a dead vCenter cannot wedge a namespace.

## The controller

The reconciler runs ordered phases and never blocks: anything still converging becomes a condition and
a requeue.

| Phase | What it converges |
|---|---|
| `media` | the OVF sources are reachable (4xx fails, 5xx requeues) |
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

## Repository layout

```
api/v1alpha1/               NestedEnvironment types (generated deepcopy, CRD)
cmd/                        the manager
internal/controller/        the reconciler: phases, conditions, finalizer
internal/phase/media|vms|vcenter|fabric/   the ordered phases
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

Not yet chosen. Upstreaming to `openshift-eng` would require Apache-2.0; the reused patterns from
`cluster-api-provider-vsphere` and `vm-operator` are Apache-2.0.
