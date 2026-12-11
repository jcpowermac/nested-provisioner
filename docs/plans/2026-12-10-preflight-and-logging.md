# Preflight checks + logging rework

> **For agentic workers:** REQUIRED SUB-SKILL: superpowers:subagent-driven-development or executing-plans.

**Goal:** fail in seconds, with a name for the problem, when the inputs are wrong — and make `oc logs`
answer "what is it doing, and why is it not converging".

**Spec:** `docs/design.md` §5.6 (waits and their budgets), §5.7 (failure semantics), §14.4 (timeout),
§14.5 (unreachable vCenter); `docs/handoff.md` "Logging is not usable for debugging".

## Global Constraints

- `go build ./...`, `go vet ./...`, `go test ./... -count=1`, `gofmt -l api cmd internal pkg` clean.
- No reconcile may block: a check that cannot answer yet is `RequeueAfter` with the reason in status.
- Every new wait has a bounded budget; a budget that expires is a `Degraded` with a reason naming what
  was unreachable, never a silent `Ready=False`.
- Tests: vcsim/httptest where possible; each new guard proven by removing it and watching its test fail.

---

### Task 1: preflight (also fixes the stuck `media` phase)

**Files:** `internal/phase/media/` (rework), `internal/vsphere/vsphere/…` if a helper is needed,
`internal/phase/fabric/vsphere.go` (datacenter/cluster existence check reads from the same place), tests.

Checks, in this order, each with its own bounded timeout and its own status message:
1. **The OVA URLs answer.** A `HEAD` against each `media.*.ovfURL`, ~15s, falling back to a one-byte
   ranged `GET` on *any* HEAD failure — a timeout, a refused connection, 5xx, 405, 501. Not only 405/501: the
   CI OVA host serves GETs for the whole appliance and never answers HEAD, so trusting HEAD alone called
   a working host unreachable. A 404 is an answer and is not retried. Report the URL, the status code and
   the error, naming the method that failed last. This is the check that today leaves
   `Ready=False` for minutes with the message "media is converging" and no cause — reproduce that first,
   then make it impossible.
2. **The hosting (parent) vCenter answers and authenticates.** Resolve the lease, connect through the
   cache, and make an authenticated call. Report `server` and the datacenter.
3. **The leased datacenter and cluster exist** in that vCenter, and the lease's datastore and networks
   resolve. Report which one was missing, by path.
4. Only then let the expensive phases run.

The phase must be idempotent and cheap on re-check (a few RPCs), and must say which check is running in
the condition reason, e.g. `Preflight/OVFUnreachable`, `Preflight/DatacenterMissing`.

### Task 2: logging rework

**Files:** `internal/vsphere/vm/ovf.go`, `internal/vsphere/vm/vm.go`, `internal/controller/*.go`,
`internal/phase/*/…`, `cmd/main.go`.

1. **One logging stack.** Replace stdlib `log.Printf` in the vSphere paths with the `logr.Logger` the
   manager injects, so every line is the same format and can be level-filtered.
2. **Throttled progress.** The OVF importer's `Log` callback fires every ~100ms per upload (tens of
   thousands of lines for the VCSA). Keep one line per 5% or 30s, whichever comes first, plus the final
   line, and drop the rest. Same for the download loop.
3. **One line per phase step**, at INFO: `phase`, `step`, `object` (host name / datacenter), outcome and
   `duration`. A failing step logs at INFO with the same fields (logr has no WARN, and ERROR is where zap
   attaches the stack trace); the phase-level failure keeps its message but not a Go stack trace, and is
   published in status rather than returned, because a returned error is controller-runtime's
   "Reconciler error" with a stack trace — expected failures (a host still booting, a lease not fulfilled,
   an OVA 404) are not programmer errors and must not look like panics.
4. **A working verbosity knob.** `--zap-log-level` (and `-v` mapped to it) must actually change what is
   emitted; DEBUG carries the per-RPC detail, INFO the step lines.

Success criterion, written into the commit body: from `oc logs` alone, a person can tell which step is
running, how long it took, and why it failed, without filtering stack traces out.
