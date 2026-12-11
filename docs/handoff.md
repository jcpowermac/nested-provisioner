# Handoff — state of the operator

Written 2026-12-10, at the end of a session that took the operator from "unit-tested" to
"running against a real vCenter for the first time". Read this before touching anything.

## Where the code is

`main` at `842923d`, pushed. 11 packages, 191 tests, race-clean, `gofmt`/`go vet`/`govulncheck` clean,
generated CRDs drift-free, Apache-2.0.

```sh
cd ~/Development/nested-provisioner
make test                        # go test ./... -count=1 -race
make manifests generate          # then `git diff --exit-code config api` must be empty
```

CI: `.github/workflows/{test,static,vuln}.yml`. `static` is gofmt+vet, **not** golangci-lint: no current
release can decode this toolchain's export data (`export data version 5 > max 2`).

## The test environment

| | |
|---|---|
| Cluster | `jcallen3` — VMC, **OCP 5.0.4**, amd64, `system:admin` |
| Kubeconfig | `/home/jcallen/before-installer-testing/vsphere-ipi/auth/kubeconfig` on **10.38.201.171**, copied locally to `~/.kube/jcallen3-vmc` |
| SSH | `ssh -i ~/.ssh/id_ed25519_github jcallen@10.38.201.171` |
| vCenter | `vcenter-130.ci.ibmc.devcluster.openshift.com`, datacenter `wldn-130-DC`, cluster `wldn-130-cl01`, datastore `wldn-130-cl01-vsan01`, network `ci-vlan-981` (a **DVPortgroup**, `dvportgroup-131`) |
| Credentials | the cluster's own: `kube-system/vsphere-creds`, identity `administrator@vsphere.local`. Extract with `jq` on the `*.username` / `*.password` keys |
| OVA host | `http://10.93.245.232:8080/` — ESXi 7.0u3q/8.0u2c/8.0u3/8.0u3g/9.0 and VCSA 7.0.3/8.0.2/8.0.3/9.1 |
| Registry | **disabled** (`managementState: Removed`, no storage, no route). Do not try to push to it |

Everything is reachable from the laptop: API server, OVA host, vCenter.

### Objects created on the cluster (leave them, they are the test fixture)

```sh
NS=vsphere-infra-helpers
oc get crd nestedenvironments.nested.openshift.io                    # our CRD
oc get crd leases.vspherecapacitymanager.splat.io                    # VCM's, installed for the old lease path (no longer read)
oc get secret nested-vcenter -n $NS                                  # username/password from kube-system/vsphere-creds
oc get lease.vspherecapacitymanager.splat.io lease-nested-test -n $NS # historical fixture: the operator no longer reads leases
oc get nestedenv np-test-1 -n $NS                                    # the run that is stuck
```

The Lease's `status` was written by hand (`oc patch --subresource=status`), because no capacity manager
runs here. It needs `name`, `region`, `zone`, `server` and `topology` or the CRD rejects it.

**The operator no longer reads that Lease, or any Lease.** Placement is `spec.deploymentTarget` (required,
every field), and `spec.lease` is now optional provenance copied to `status.leaseRef` and read by
nothing. The RBAC on leases is gone with it. A CR for this environment needs `deploymentTarget` set to
the topology in the table above and no `lease` at all.

### How to run the controller here (no image, no registry)

```sh
export KUBECONFIG=~/.kube/jcallen3-vmc
cd ~/Development/nested-provisioner
GOTOOLCHAIN=auto go build -o /tmp/np-manager ./cmd
pkill -x np-manager        # never `pkill -f np-manager`: it matches the ssh/shell command line itself
(nohup /tmp/np-manager > /tmp/np.log 2>&1 &)
oc annotate nestedenv np-test-1 -n vsphere-infra-helpers run=$(date +%s) --overwrite   # force a reconcile
tail -f /tmp/np.log
```

## What the real run proved

Everything up to and including the OVF import worked against real infrastructure:

- Lease read, `status.server` / `topology.datacenter` / `computeCluster` / `datastore` / `networks` parsed
- credential Secret resolved, session authenticated to the real vCenter, finder resolved the leased DC,
  cluster, datastore and the DVPortgroup
- topology derived from the spec; conditions and `status.topology` written correctly
- CRD schema enforcement verified on the API server (`spec.failureDomains: Required value`)
- controller-side semantic validation verified (`Degraded/InvalidSpec` for a non-http OVF scheme)
- finalizer added; blocked teardown reachable

## Three real bugs the deploy found (all fixed and pushed)

1. **Placement** (`0aa764c`): hosts and the appliance were cloned into the **nested** datacenter name
   from the spec (`cidatacenter-nested-0`) against the **hosting** vCenter, where it cannot exist yet.
   Placement now comes from the Lease (`vsphere.Target.Datacenter/Cluster/Networks`), and the spec's
   names are only used by the fabric phase, which creates them inside the nested vCenter.
2. **`.ova` parsing** (`fca3200`): the OVF path read the URL as XML. An appliance is a tar archive with
   the descriptor inside, so line 1 is binary. Now uses govmomi's `ovf/importer`, downloads to a temp
   file, and addresses the archive by its descriptor **entry name** (the reader matches entry names, not
   archive paths).
3. **Network mapping** (`842923d`): "Network 1" was hardcoded; the ESXi appliance declares **"VM
   Network"**. Unmapped, vSphere fails the import with *"Host did not have any virtual network
   defined"*, which reads like a host problem. Mappings are now built from the descriptor's own
   NetworkSection, and the importer's `Log` is wired up because govmomi only *logs* a rejected mapping.

## Where it stopped, and the next step

`np-test-1` is `Degraded` with:

```
vms: host np-test-1-1: ovf: import "np-test-1-1": Host did not have any virtual network defined.
```

**The mapping is not the problem.** A direct diagnostic (`/tmp/diag`, throwaway, not in the repo) ran the
same import against the same vCenter:

- with the OVF's `VM Network` mapped to `ci-vlan-981` → **the VM was created** (`vm-9529`), i.e. the
  mapping is valid and the import works
- unmapped → the same "Host did not have any virtual network defined"

So the controller is not applying the mapping it computes. Start there:

1. Run the controller with the new build and confirm the `ovf:` log lines appear at all — if they do not,
   the binary being run is stale or the mapping code is unreachable (the `opts` struct is built before
   `archiveEntry`, and `opts.NetworkMapping` is set afterwards; check that ordering survived).
2. Compare against `/tmp/diag/main.go`, which is known-good: same `Importer`, `Folder: "vm"`,
   `ResourcePool: cluster.ResourcePool()`, `Archive: &importer.TapeArchive{...}`.
3. If it then fails deeper (disk upload of an 864 MB appliance), the next suspects are the folder
   `vm/nested` (create it first, the fabric phase is not in the pipeline for hosts) and the `Host` field
   on `Importer`, which is `nil` in both paths.

Expect the first success to take 10-20 minutes: the ESXi OVA is 864 MB, downloaded then uploaded.

## Not done

- **M3 remainder**: NFS mounts. `docs/design.md` Appendix A marks each row's status.
- **M4** guest-ops certificates (`phase/certs` does not exist).
- **M5** the GC sweep for leaked environments: implemented (`controller.Sweeper`, `--sweep-interval`).
  It gates on two things — no `NestedEnvironment` of the owner's name, **and** the
  `nested.openshift.io/job-namespace` namespace recorded on the VMs is gone — and it reads no Lease.
  Inventory comes from the sweep credential Secret (`--sweep-credentials-secret`): its
  `<vcenter>.username` key set is which vCenters are scanned, one connect each, then every datacenter,
  then the `nested` folder in each. A datacenter without that folder is skipped quietly; **any
  unscannable vCenter, datacenter or Namespace means the pass destroys nothing** and reports it.
  VMs created before the job-namespace annotation existed are not sweepable — the safe direction.
  The Namespace check needs the one cluster-scoped grant in `deploy.yaml` (`get` on `namespaces`); with
  it absent the sweep reclaims nothing and says so on every pass rather than looking healthy.
- **M6** the CI step (the `commands.sh` that creates the CR and waits) — does not exist. Nothing in
  `openshift/release` has been touched.
- **A real Lease**: the one here is hand-written. `vsphere-capacity-manager` is not deployed anywhere in
  this setup.
- **The image**: builds fine on-cluster (the build reached "Successfully tagged"), but cannot be pushed:
  the registry is disabled. A real deployment needs quay, or a registry with storage.
- **A DVS whose product version is older than the vCenter cannot take its own hosts.** The nested
  switch was created pinned to the Ansible's `6.6.0`, which advertises an `embeddedEsx 6.6`
  compatibility envelope; joining an ESXi **8.0.3** host was then rejected with the misleading
  `DvsOperationBulkFault → InvalidArgument: A specified parameter was not correct: spec.vmwareSetting`
  (not a property our spec can set — govmomi exposes no such field). Upgrading the switch to the
  vCenter's version fixed it immediately. `EnsureDvs` now resolves the version from
  `QueryAvailableDvsSpec` at creation **and upgrades an existing stale switch**
  (`PerformDvsProductSpecOperation` with `upgrade`), and the `dvs host` step is enabled again.
  Lesson worth keeping: that fault string means "switch version too old", not "bad host spec".
- **Logging is not usable for debugging** (asked for after the 2026-12-10 session; do this before the
  next on-call rotation). What is wrong, observed first-hand:
  - every ordinary phase failure prints a full controller-runtime stack trace, so the actual message is
    buried; you end up filtering `^github|^sigs|^k8s` out of `oc logs` by hand.
  - there is no progress signal at all for the long steps: a 9GB VCSA download and import logs nothing
    for ~35 minutes, so "is it stuck?" is unanswerable from the pod.
  - two log formats are mixed: govmomi paths go through stdlib `log` (`2026/12/10 10:42:30 ovf: ...`)
    while the manager uses zap (`2026-12-10T…Z INFO`), so nothing can be level-filtered.
  - the OVF importer's upload progress logs every ~100ms (`Uploading … (62%, 4.9MiB/s)`), which for the
    VCSA is tens of thousands of lines that bury the one error that matters.
  - no structured fields, so you cannot filter per host or per datacenter; no step start/finish with
    duration; vCenter task references are never logged, so correlating with the vCenter task list is
    guesswork.
  - verbosity is not wired: `--zap-log-level`/`-v` do nothing, so there is no way to ask for detail
    without a rebuild.
  Fix sketch: logr everywhere (drop stdlib `log` in `internal/vsphere/vm/ovf.go`), throttled progress
  (every 30s or 5%, not per chunk), one INFO line per phase step with `phase`, `step`, `host`/`object`
  and `duration`, expected failures logged with the message and no stack, and a real `--zap-log-level`
  flag. Keep `.status` the primary surface; logs are for "why is it not converging".

- **Upgrading past the `deploymentTarget` change**: environments created under the old schema
  (`spec.lease`, no `spec.deploymentTarget`) resolve to an empty target, so the fabric steps cannot
  locate their objects. Teardown now reclaims their **VMs** by owner annotation discovered through the
  credential Secret (design §8), skips the fabric steps with a recorded reason, and names the remainder
  in the condition. Anything orphaned *before* the `nested.openshift.io/job-namespace` annotation
  existed cannot be reached by the sweep either — the sweep fails closed on an unknown namespace — so
  such VMs need a one-time manual delete by owner annotation. That is the safe direction, not a gap to
  paper over.

## Traps worth remembering

- `pkill -f <name>` in an ssh command kills the ssh shell itself. Use `pkill -x`.
- `git commit -m "…"` with backticks executes them. Use `-F <file>` (one commit already had to be
  amended for this).
- VMC clusters have **no standard portgroup** — every network is a DVPortgroup. Anything that assumes
  "VM Network" as a standard network fails here.
- The OCP 5 build API exists, and an in-cluster binary build works, but the build output must be a
  `DockerImage` referencing the registry service *and* the registry must be enabled; `ImageStreamTag`
  output does not resolve without an existing tag.
- `/tmp/esxi.ova` (864 MB) and `/tmp/diag` are scratch; delete them.
