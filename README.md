# nested-provisioner

A Go provisioner for **nested vSphere environments** — the ESXi hosts and vCenter that
OpenShift CI (and anyone else) needs in order to test against vSphere without a physical lab.

This repository replaces [`openshift-eng/nested-ova-ansible`](https://github.com/openshift-eng/nested-ova-ansible):
1,277 lines of Ansible across 9 playbooks, executed from Prow through `ansible_runner`.

**Status: design phase.** See [`docs/design.md`](docs/design.md). No code yet.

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

There is no state file to keep, no controller to run, and no new operator to deploy. The vCenter,
folders, resource pools and networks are already leased per job, and everything the provisioner
creates is named from `CLUSTER_NAME`, so **ownership is derivable by name**. That makes the whole
"infrastructure as code" state machine unnecessary: `up` ensures, `down` deletes by name.

## Shape

```
nested-provisioner up   --platform ${SHARED_DIR}/nested-ansible-platform.yaml
nested-provisioner down --platform ${SHARED_DIR}/nested-ansible-platform.yaml
nested-provisioner status --platform ${SHARED_DIR}/nested-ansible-platform.yaml   # drift/partial create
```

Runs as a Prow step, in one pod, with no cluster access and no persistent state. The input and
output contract is byte-identical to today's step, so the `ci-operator` refs and chains that consume
it need no changes.

## Documentation

- [`docs/design.md`](docs/design.md) — problem, constraints, decision, package layout, code-reuse
  map against `cluster-api-provider-vsphere` and `vm-operator`, milestones, and the parity checklist
  that defines "done".

## Licence

Not yet chosen. Upstreaming to `openshift-eng` would require Apache-2.0; the reused code from
`cluster-api-provider-vsphere` and `vm-operator` is Apache-2.0 and must keep its headers.
