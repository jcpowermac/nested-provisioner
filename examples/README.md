# Examples

## `nestedenvironment.yaml`

Two failure domains, three nested ESXi hosts (one with its own `sizing`), the OVAs, the credentials
Secret. Every field is commented with what it does and what the schema enforces on it.

Read [`../docs/api.md`](../docs/api.md) for the field reference and [`../docs/design.md`](../docs/design.md)
§13.3 for why the API is shaped this way.

### What it needs before it can become `Ready`

1. **The CRD and the manager.** `make deploy-local` does both, and prints whether the input below
   exists (`../docs/developing.md`).
2. **The credential Secret.** Included in the example with placeholders. It holds `<server>.username`
   and `<server>.password` for the **hosting** vCenter — the one `spec.deploymentTarget` names — not the
   nested vCenter this operator creates. Written by hand: no VSO, no CSI projection.

No Lease is needed: `spec.lease` is optional provenance, read from nowhere. The example environment
becomes `Ready` with no `vsphere-capacity-manager` anywhere.

The files are applied **into the controller's namespace** (`vsphere-infra-helpers`), never a `ci-op-*`
namespace: those are TTL-reaped, and teardown would be reaped with them.

```sh
# edit the two placeholders first
oc apply -f examples/nestedenvironment.yaml
```

### The Lease, when the job happens to hold one

Provenance only. The controller does **not** read this object — not for placement, not for credentials,
not for capacity, not for teardown, not for the sweep — so the example environment needs no Lease at
all. If the job has one, put its name in `spec.lease` and the operator copies it to `status.leaseRef` so
a human can trace which lease was handed over. Shown as a comment so nobody applies it.

```yaml
# apiVersion: vspherecapacitymanager.splat.io/v1
# kind: Lease
# metadata:
#   name: my-cluster-abc123-lease
#   namespace: vsphere-infra-helpers
# spec: {}                          # the request: pool selector, vcpus/memory/storage, job link. Not ours.
# status:                           # written by vsphere-capacity-manager once the lease is fulfilled
#   server: vcenter.example.com     # the HOSTING vCenter
#   topology:
#     datacenter: /dc0              # inventory paths are reduced to their base name by this operator
#     computeCluster: /dc0/host/cluster0
#     datastore: /dc0/datastore/ds0
#     networks: [/dc0/network/VM Network]
#   poolInfo: []                    # multi-pool leases put server+topology here instead
```

### Watching it

```sh
oc get nestedenv my-cluster-abc123 -n vsphere-infra-helpers        # READY / REASON / AGE
oc wait --for=condition=Ready nestedenv/my-cluster-abc123 -n vsphere-infra-helpers --timeout=60m
oc get nestedenv my-cluster-abc123 -n vsphere-infra-helpers -o yaml # conditions, objects[], vcenter
```

Wait longer than `spec.timeoutSeconds` (5400s here): that is the controller's budget, not the caller's.
A real environment takes 20-40 minutes, most of it the appliance booting and the hosts connecting. The
two values the installer needs are `.status.vcenter.address` and `.status.vcenter.caCert`.

`spec` is immutable. To change this environment, delete it and recreate it; teardown is the deletion,
driven by the finalizer and the `nested.openshift.io/owner` label.

## Credentials

The referenced Secret is read with **one credential pair per vCenter**, keyed by
`spec.deploymentTarget.server`, which is the shape the cluster's own
`kube-system/vsphere-creds` uses:

```yaml
data:
  vcenter-130.ci.ibmc.devcluster.openshift.com.username: YWRtaW5pc3RyYXRvckB2c3BoZXJlLmxvY2Fs
  vcenter-130.ci.ibmc.devcluster.openshift.com.password: <base64>
```

A secret with only a flat `username`/`password` does not work: with more than one
vCenter in the secret there is no way to tell which pair is meant, so the operator
requires `spec.deploymentTarget.server` to name it.
