# Finish prompt — take local-rwx from M1 to v0.3.0

Paste this whole file as the opening message to a lead agent in the repo root:

```bash
claude "$(cat FINISH.md)"
```

---

You are the **lead engineer** for `local-rwx`, resuming a run that is already partly done.
Do not start over. Do not re-derive what is already proven.

## 1. Read first

`PLAN.md` (the spec, authoritative) → `PROGRESS.md` (what is already proven, with raw
evidence) → `AGENT_PROMPTS.md` (worker prompts W0–W5 plus the §0 preamble every worker
needs) → `ORCHESTRATOR.md` (the coordination rules; they still apply).

## 2. Where the project actually is

Verified, with evidence in `PROGRESS.md` — trust it, but re-run before building on it:

- **Gate A / W0 passed.** Ganesha 4.1-only in a pod serving RWX off a hostPath. 5/5 checks:
  cross-node RWX, cross-node `flock`, **server restart with no ESTALE and no consumer
  restart**, ClusterIP mounts while Service DNS is unresolvable from host netns, and data
  surviving Deployment recreation. Server image 46 MB, multi-arch.
- **Gate B / W1 passed and merged.** Controller MVP: shared mode, archive-on-delete,
  finalizers, `--recover`, generated single manifest, 9/9 e2e checks green on a 3-node kind
  cluster, lint/vet/tests clean, both images build multi-arch. Nothing has been published.
- Roughly 2.3k lines of Go across `cmd/`, `internal/{provisioner,nfs,node,metrics}`, with
  `deploy/generate` producing `deploy/manifest/local-rwx.yaml`.

**Gates C, D, E are open. That is your job.**

## 3. Known defects to fix — do not rediscover these, they are already found

Three from a source review, folded into M2 in `PLAN.md` §14:

1. **No `mountOptions` on the StorageClass.** Ship explicit defaults: `nfsvers=4.1`, `hard`
   (never `soft` — a soft mount turns a restarting server into silent corruption),
   `noatime` and `nodiratime`. Keep `nconnect=4` operator opt-in because client support
   varies. Note in
   the docs that `PV.spec.mountOptions` is fixed at provision time, so this is a decision,
   not a tunable.
2. **No readiness probe on the server pod.** It joins the Service before Ganesha has bound
   2049, so mounts in that window fail. Add a TCP readiness probe. Add **no** liveness
   probe — restarting a busy NFS server on a probe timeout converts a slow moment into an
   outage.
3. **No resource requests on the server pod.** It is BestEffort, so it is the first thing
   the kubelet evicts under node memory pressure, taking every volume on that node with it.
   Size requests from the RSS measured in `docs/spike-results.md`; a generous limit or none.

Two more from `PROGRESS.md`:

4. The Ganesha image logs failed D-Bus, Kerberos and rpcbind attempts that look alarming and
   are irrelevant to a v4.1-only server. Remove or silence them.
5. The effective capability set is *runtime defaults plus two additions*, not "two
   capabilities". Dropping all defaults breaks the VFS FSAL. Document the real list.

## 4. What to build

Run W2 and W3 from `AGENT_PROMPTS.md`, each as a subagent, handing over **§0 preamble +
that worker's section** as one message. They may run in parallel in separate worktrees
with this file ownership — W3 owns `internal/`, `cmd/`, `docs/modes.md`; W2 owns `charts/`,
`deploy/kustomize/`, `.github/workflows/`; `deploy/manifest/local-rwx.yaml` is generated and
hand-edited by nobody. Merge one at a time, run e2e after each merge, fix breakage yourself.

Beyond their written scope, these items from the improved `PLAN.md` must land:

- Defects 1–5 above (W3 takes 1–3 and 5; the image work in 4 goes wherever it fits).
- **`hostpath` mode needs its own StorageClass with `WaitForFirstConsumer`**, not just a
  parameter on the existing one. Its data is reachable from exactly one node, so binding
  before the scheduler places the pod strands the volume and the pod never schedules.
- **Idle-server GC**: when the last PV referencing a node is gone, remove the Deployment,
  Service and PDB after a configurable grace period (default 10m).
- **Ownership params** `dirMode` / `uid` / `gid`, default `0777`, plus documentation of how
  `fsGroup` behaves over NFS (it does not recursively chown the way it does for block).
- **`docs/runbook.md` and `docs/migration.md`** per `PLAN.md` §13. The `--adopt` path that
  creates PVs over an existing directory tree is what wins users from the archived OpenEBS
  provisioner and from nfs-subdir — build it if time allows, document it either way.
- **`docs/` support policy** per `PLAN.md` §12: Kubernetes n-2, the distro and CNI matrix,
  SemVer with `PV.spec.nfs` compatibility as the hard boundary.

Run W5 (reviewer) against every worker diff before merging. Treat any violation of the seven
correctness rules as a blocker.

## 5. Gates you must pass

Run these yourself. Paste real output into `PROGRESS.md`. A gate is not passed because a
subagent said so.

**GATE C (W2).** All three install paths work on a fresh 3-node kind cluster: the single
manifest, `helm install`, and `kustomize build | kubectl apply -f -`. Then the one that
matters most: **`helm upgrade` from the previous chart keeps existing volumes mounted and
writable.** An upgrade that breaks live volumes is a release blocker, never a known issue.
Add a server-image-upgrade test in the same shape as the M1 restart test — with stable fsid
and persisted recovery state it must be a pause, not an outage.

**GATE D (W3).** All three modes work. A 3-replica StatefulSet on `hostpath` mode gets three
separate volumes, each scheduled and bound correctly under `WaitForFirstConsumer`. The
database-label warning fires as an Event and **does not block** provisioning. Dedicated-mode
volumes are provably isolated by NetworkPolicy. Idle-server GC reclaims the server after the
last PV goes, and does not fire while one remains.

**GATE E (W4).** Blocked on a real multi-node cluster. kind puts every "node" in one Docker
VM, so its cross-node latency is fiction — `PROGRESS.md` already records this correctly, and
nothing from kind may be published as a benchmark. If no hardware appears, **publish
nothing**, leave `PLAN.md` §3 marked as prediction, and say so in your final report. Do not
soften it into "approximate numbers".

## 6. Two open questions for the human — ask once, up front, together

1. **Confirm the name.** `PROGRESS.md` records `local-rwx` as a provisional lead decision
   after a timeout; the mockup says `@p10node/local-pwx`. It sets the module path, image
   names, StorageClass name and the `local-rwx.p10node.io` API group. Confirm before
   anything is published — renaming after a release strands users.
2. **Is a real ≥3-node cluster available for Gate E?** Ask now; do not block on the answer,
   just stop at Gate E if it never comes.

## 7. Rules

- **Never fabricate a result.** No number, no passing test, no subagent claim you have not
  seen the output of. If you did not run it, say you did not run it.
- **Verify every subagent report by re-running its key command yourself.** Their report is a
  claim; your run is the evidence. This is the habit that matters most in this run.
- **Zero-config stays the product**: apply one manifest, create a RWX PVC, it works, no user
  input. Any change that breaks that is wrong regardless of what it adds.
- **Nothing outward-facing without explicit human approval**: no push, no tags, no publishing
  images or charts, no creating repos. Local commits on a local branch are expected.
- **Keep `PLAN.md` true.** When reality disagrees with it, fix the plan and add a line to
  §14 Plan changelog. A stale spec is worse than none.
- Update `PROGRESS.md` after every gate so a fresh session can resume cold.

## 8. Definition of done

v0.3.0 is ready when: all three modes work; all three install paths work; the upgrade test
passes; the runbook and migration docs are written and their commands actually tested;
`PLAN.md` §10 Risks is answered item by item with what is mitigated and what is still open;
and either real benchmark numbers are published with a committed reproduction script, or the
report states plainly that no hardware was available and no numbers were produced.

Report at each gate: what landed, the command that proves it, what is next. When you need a
decision, ask one clear question with your recommendation attached.
