# Developing

If you are looking for the API rather than the build, start with
[`api.md`](api.md), and for how a reconcile actually runs, [`architecture.md`](architecture.md).

The provisioner is a Kubernetes operator. There is no CLI: you ask for an
environment by creating a `NestedEnvironment`, and you remove it by deleting
that object. See `docs/design.md` §13 for the API and §14 for the production
failure modes the code defends against.

## Prerequisites

```sh
go install github.com/operator-framework/operator-sdk/cmd/operator-sdk@latest   # needs libgpgme
```

`make test` needs no API server, so the envtest binaries are not required. `make envtest` remains for
anyone adding an envtest suite later. `golangci-lint` (`make lint`) is installed on demand but current
releases cannot read this module's Go export data; `go vet` is the gate that works.

## Build and test

```sh
make manifests generate          # CRD, RBAC, deepcopy
make test                        # go test ./... (unit, fake client, vcsim, manifest)
go build ./...

```

The tests need no cluster and no vCenter:

| Suite | What it uses |
|---|---|
| `api/v1alpha1` | JSON tag round-trip, deepcopy independence, generated-CRD marker assertions |
| `internal/platform` | pure derivation and validation |
| `internal/controller` | controller-runtime fake client, with stub phases |
| `internal/deploy` | parses `deploy.yaml`: pinned image, namespaced Role, no ClusterRole |
| `internal/phase/*` | the phase contracts: ordering, short-circuit, conditions, status hand-off |
| `internal/vsphere` | govmomi `simulator` (vcsim) in-process: connection, cache, CA certificate |
| `internal/vsphere/vm` | vcsim: clone, OVF import with vApp properties, disk resize, power |
| `internal/vsphere/ensure` | vcsim for the objects it models (datacenter, cluster, host, DVS, portgroup, host group); fakes for VMFS and vAPI tags |

### What vcsim does not cover

`docs/design.md` §9 has the verified matrix. In short: the distributed switch, clusters, host add and
host groups **are** simulated; VMFS datastore creation and vAPI tags are **not**, and guest Tools/IP
are simulated rather than real. Anything touching those needs the leased run below.

## First deploy (no registry needed)

`make deploy-local` builds the image **on the cluster** from the working tree (a binary build, so no
registry or push credentials) and points the Deployment at the resulting ImageStream:

```sh
export KUBECONFIG=/path/to/kubeconfig
make deploy-local                                  # namespace vsphere-infra-helpers, secret nested-vcenter
make deploy-local NAMESPACE=my-ns SECRET=my-secret # or name them
```

It applies the CRD, creates the namespace, runs the build, applies `deploy.yaml`, overrides the image,
waits for the rollout, then prints whether the two things the controller needs actually exist:

- **a Lease** — `lease.vspherecapacitymanager.splat.io` in the namespace. Without the CRD installed on
  the cluster, reading the Lease is a hard error, not a transient one; without a Lease object the
  environment sits in `ErrLeasePending` and requeues.
- **the credential Secret** — keys `username` and `password` for the *hosting* vCenter. Written by hand,
  per §13.3.

Then:

```sh
oc logs -n vsphere-infra-helpers deploy/nested-provisioner -f     # one line per object it converges
oc get nestedenv -n vsphere-infra-helpers                          # READY / REASON
```

A first real environment takes 20-40 minutes. Expect the first failures to be in the two adapters that
have never run against a real vCenter (VMFS formatting and vAPI tags: `internal/vsphere/ensure/vmfs_host.go`,
`tags_vapi.go`); `docs/design.md` Appendix A lists which behaviour rows are `partial` and why.

## Run against a leased vCenter

You need a lease and its kubeconfig. Both come from the same vault mount the CI
steps use:

```sh
export KUBECONFIG=/var/run/vault/vsphere-ibmcloud-ci/vsphere-capacity-manager-kubeconfig
NS=vsphere-infra-helpers

oc apply -f config/crd/bases/nested.openshift.io_nestedenvironments.yaml
oc apply -f deploy.yaml                       # or: make deploy IMG=quay.io/you/nested-provisioner:dev

cat <<'EOF' | oc apply -f -
apiVersion: nested.openshift.io/v1alpha1
kind: NestedEnvironment
metadata:
  name: my-cluster-abc123          # CLUSTER_NAME; the CR's own name, used to label what it creates
  namespace: vsphere-infra-helpers
spec:
  lease:
    name: my-lease
  credentialsSecret:
    name: nested-vcenter           # keys: username, password
  media:
    esxi:    {ovfURL: "http://<ova-host>/Nested_ESXi7.0u3q_Appliance_Template_v1.ova", version: "7.0u3q"}
    vcenter: {ovfURL: "http://<ova-host>/VMware-vCenter-Server-Appliance-8.0.2.00100-22617221_OVF10.ova", version: "8.0u2c"}
  sizing:
    cpus: 8
    memoryMiB: 32768
    diskGiB: 1024
  hosts:
    - name: my-cluster-abc123-1
      failureDomain: zone-1
  failureDomains:
    - name: zone-1
      datacenter: cidatacenter-nested-0
      cluster: cicluster-nested-0
      networks: ["VM Network"]
EOF

oc get nestedenv my-cluster-abc123 -n "$NS" -w        # READY / REASON columns
oc get nestedenv my-cluster-abc123 -n "$NS" -o yaml   # .status is the detail
```

Teardown is the deletion:

```sh
oc delete nestedenv my-cluster-abc123 -n "$NS" --wait=true --timeout=30m
```

If teardown blocks on an unreachable vCenter, the controller records
`DeletingBlocked`, keeps retrying for 30 minutes, then releases the finalizer and
leaves the rest to the label sweep. The objects keep the
`nested.openshift.io/owner` label, so they remain findable.

## Where the logs are

```sh
oc logs -n "$NS" deploy/nested-provisioner -f
```

The controller logs one line per object it converges. Job-side evidence (a CR's
status, events) is the step's responsibility: the step dumps `oc describe` and
events into `$ARTIFACT_DIR` when its wait fails, because the Prow log only sees
the wait.

## Notes

- One cached connection per vCenter, TTL-bounded, invalidated on an auth failure. Do not open a
  connection per reconcile: it leaks a session and a keepalive goroutine.
- `spec` is immutable. To change a running environment, delete and recreate it.
- Anything still converging is a condition plus a requeue. A phase must never sleep or block a worker.
- The CR lives in `vsphere-infra-helpers`, never in a `ci-op-*` namespace: those
  are TTL-reaped, and teardown would go with them.
