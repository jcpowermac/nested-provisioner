# Examples

## `nestedenvironment.yaml`

Two failure domains, three nested ESXi hosts (one with its own `sizing`), the OVAs, the credentials
Secret. Every field is commented with what it does and what the schema enforces on it.

Read [`../docs/api.md`](../docs/api.md) for the field reference and [`../docs/design.md`](../docs/design.md)
§13.3 for why the API is shaped this way.

### What it needs before it can become `Ready`

1. **The CRD and the manager.** `make deploy-local` does both, and prints whether the two inputs below
   exist (`../docs/developing.md`).
2. **The Lease.** Created by `vsphere-capacity-manager` in the same namespace — not by you and not by
   this example. Without the CRD installed on the cluster, reading the Lease is a hard error rather
   than a transient one; without a Lease object the environment waits with `Ready=False` and reason
   `preflight/LeasePending`, requeuing — a wait, not a `Degraded`.
3. **The credential Secret.** Included in the example with placeholders. It holds `username` and
   `password` for the **hosting** vCenter — the one the Lease places the appliances in — not the nested
   vCenter this operator creates. Written by hand: no VSO, no CSI projection.

The files are applied **into the controller's namespace** (`vsphere-infra-helpers`), never a `ci-op-*`
namespace: those are TTL-reaped, and teardown would be reaped with them.

```sh
# edit the two placeholders first
oc apply -f examples/nestedenvironment.yaml
```

### The Lease, for reference only

This is the shape the controller reads, shown as a comment so nobody applies it: the Lease is
`vsphere-capacity-manager`'s object, and its `status` is written by that controller. Only `status.server`
and `status.topology` (or `status.poolInfo[0].topology`) are read here; `spec.vcpus`, `spec.memory` and
`spec.storage` are for other consumers and are ignored.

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
the server name the Lease reports, which is the shape the cluster's own
`kube-system/vsphere-creds` uses:

```yaml
data:
  vcenter-130.ci.ibmc.devcluster.openshift.com.username: YWRtaW5pc3RyYXRvckB2c3BoZXJlLmxvY2Fs
  vcenter-130.ci.ibmc.devcluster.openshift.com.password: <base64>
```

A secret with only a flat `username`/`password` no longer works: with more than one
vCenter in the secret there is no way to tell which pair is meant, so the operator
requires the lease's server to name it. The server comes from `lease.status.server`;
the CR does not name a vCenter.
