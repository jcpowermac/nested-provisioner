# nested-provisioner

A Go provisioner for **nested vSphere environments** — the ESXi hosts and vCenter that
OpenShift CI (and anyone else) needs in order to test against vSphere without a physical lab.

This repository replaces [`openshift-eng/nested-ova-ansible`](https://github.com/openshift-eng/nested-ova-ansible):
1,277 lines of Ansible across 9 playbooks, executed from Prow through `ansible_runner`.

**Status: M0 — operator skeleton.** The `NestedEnvironment` CRD, the reconciler (conditions,
finalizer, reverse-order teardown) and the first `Ensure*` functions exist and are tested; no phase
provisions anything yet. See [`docs/design.md`](docs/design.md) for the design,
[`docs/developing.md`](docs/developing.md) for how to build, test and run it, and `AGENTS.md` for the
conventions.

## Why

The Ansible works, and it is load-bearing for vSphere CI. It is also:

- **untyped** — topology arrives as a YAML blob, flows through `set_fact`/`hostvars`/`index_var`,
  and every failure surfaces as a Jinja template error;
- **serial** — hosts are provisioned one at a time with `serial: 1` and `pause: seconds: 10`,
  so a 4-host environment costs ~4× the wall clock it needs to;
- **un-pinned** — module behaviour comes from whatever `community.vmware` collection resolves at
  image build time, and `pip install --upgrade git+https://github.com/vmware/vsphere-automation-sdk-python`
  in the `Containerfile` means the vSphere SDK is not reproducible at all;
- **imperative in YAML** — the ordering that matters (wait for Tools, wait for TCP/443, patch NICs
  after clone because `vmware_guest` cannot enable them) is encoded in `until:`/`retries:`/`delay:`
  and comments.

There is no state file. The vCenter, folders, resource pools and networks are already leased per
job, and everything the provisioner creates is named from `CLUSTER_NAME` and labelled
`nested.openshift.io/owner`, so **ownership is derivable**. That makes the whole "infrastructure as
code" state machine unnecessary: the reconciler ensures, the finalizer deletes, and the label sweep
finds what a failed teardown left behind.

The controller lives on the vSphere build cluster next to the capacity manager, so a job that dies
mid-provision does not leave a half-built environment behind: the object is still there, and the
controller keeps going.

## Shape

One custom resource per environment, reconciled by a controller on the vSphere build cluster:

```yaml
kind: NestedEnvironment          # nested.openshift.io/v1alpha1
spec:
  lease: {name: ...}             # the vsphere-capacity-manager Lease it is scoped to
  media: {esxi: {ovfURL: ...}, vcenter: {ovfURL: ...}}
  failureDomains: [{name: zone-1, datacenter: ..., cluster: ..., networks: [...]}]
```

A Prow step creates it with `oc create -f -`, waits for `Ready`, and reads the three values it needs
out of `.status`. Teardown is `oc delete` and the finalizer. The step's input and output contract is
unchanged, so the `ci-operator` refs and chains that consume it need no edits.

## Documentation

- [`docs/design.md`](docs/design.md) — problem, constraints, decision, API, reconcile contract, code
  reuse against `cluster-api-provider-vsphere` and `vm-operator`, production failure modes, milestones,
  and the parity checklist that defines "done".
- [`docs/developing.md`](docs/developing.md) — build, test, leased run, teardown.
- [`AGENTS.md`](AGENTS.md) — conventions for agents working here.

## Licence

Not yet chosen. Upstreaming to `openshift-eng` would require Apache-2.0; the reused code from
`cluster-api-provider-vsphere` and `vm-operator` is Apache-2.0 and must keep its headers.
