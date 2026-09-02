# Finish prompt — take local-rwx from merged W2+W3 to v0.3.0

Paste this whole file as the opening message to a lead agent in the repo root:

```bash
claude "$(cat FINISH.md)"
```

---

You are the **lead engineer** for `local-rwx`, resuming a run that is mostly built.
Do not start over. Do not re-derive what is already proven. The code for W1, W2 and W3
is written and merged; what is missing is **integration, verification and evidence**.

## 1. Read first

`PLAN.md` (the spec, authoritative) → `PROGRESS.md` (what is proven, with raw evidence) →
`AGENT_PROMPTS.md` §0 preamble and W5 (the reviewer prompt) → `ORCHESTRATOR.md`.

Skip the W2 and W3 build prompts. Their code exists. Read them only to check scope.

## 2. Where the project actually is

- **Gate A / W0 passed**, evidence in `PROGRESS.md`. Ganesha NFSv4.1 in a pod over hostPath,
  5/5 checks including server restart with no ESTALE.
- **Gate B / W1 passed and merged** (`bff3a9c`). 9/9 e2e checks on 3-node kind.
- **W3 modes merged** (`ae07412`): `dedicated`, `hostpath`, idle-server GC, `dirMode`/`uid`/
  `gid`, mountOptions defaults, server readiness probe + resource requests, database-label
  warning Event, node agent (`--agent` flag on the controller binary, DaemonSet in the
  generator).
- **W2 packaging merged** (`4490eac`): Helm chart, kustomize base + 3 overlays, CI, signed
  release workflow, `test/packaging/acceptance.sh` with a `helm upgrade` scenario, and
  Helm/kustomize↔manifest equivalence tests.
- **Gates C, D, E are open, and merged `main` is currently red.** That is your job.

`go build`, `go vet` and `go test ./...` pass on `main` as of this writing. Re-run them.

## 3. Blockers on merged main — fix these first, they are already found

**B1. The generated manifest is stale. CI on `main` fails today.**
`go run ./deploy/generate` produces an 88-line diff against the committed
`deploy/manifest/local-rwx.yaml`. W2 packaged the pre-W3 manifest and the merge never
regenerated. Missing from every install path: the `networkpolicies` RBAC rule, the
`local-rwx-hostpath` StorageClass with `WaitForFirstConsumer`, the `local-rwx-agent`
ServiceAccount/ClusterRole/ClusterRoleBinding/DaemonSet, `mountOptions` and `dirMode` on the
default class. Verify with:

```sh
make generate && git diff --stat -- deploy/manifest/local-rwx.yaml
```

**B2. Dedicated mode is broken on every install path** because of B1: the installed
ClusterRole has no `networking.k8s.io/networkpolicies` verbs, and
`internal/nfs/dedicated.go` creates a NetworkPolicy per volume. It fails `Forbidden` at
provision time. This alone fails Gate D.

**B3. The two hand-maintained copies of the manifest are stale in the same way.**
`deploy/kustomize/base/install.yaml` is byte-identical to the stale manifest, and
`charts/local-rwx/files/install.tpl` is a templated copy of it. The equivalence tests pass
only because all three are equally stale — regenerate the manifest and both will fail.
Sync all three, and expose the new objects as Helm values in the same style as the existing
ones (hostpath class toggle, agent DaemonSet toggle, mountOptions, dirMode/uid/gid, GC
grace). Do not invent knobs the controller does not support.

**B4. `make verify` cannot catch B1.** It runs `make generate` then `git diff --check`,
which only reports whitespace damage and exits 0 on a stale-but-regenerated file. Change it
to `git diff --exit-code` so a local verify fails the same way CI does.

**B5. e2e has not run since the W2 and W3 merges.** The newest passing log
(`.tmp/e2e-gate-b-merged/run.log`) predates them by three hours. Merged-main correctness is
unverified. Run `make e2e` before building anything on top.

## 4. Source defects found by review — fix, do not rediscover

1. **`StorageClass.mountOptions` is ignored.** `internal/provisioner/provisioner.go` hardcodes
   `[]string{"nfsvers=4.1","hard","noatime","nodiratime","nconnect=4"}` into
   `pv.Spec.MountOptions`. `options.StorageClass.MountOptions` is available and unused, so the
   `mountOptions:` field the generator writes into the class — and any Helm value over it — is
   decorative. Read the class, fall back to the defaults when it is empty, and **reject `soft`
   with a clear Event**: a soft mount over a restarting server is silent corruption, and this
   is the one option a user must not be able to set by accident.
2. **No free-space floor.** `PLAN.md` §13 promises "refuse to provision below a floor". The
   agent publishes `local-rwx.p10node.io/free-bytes`, but `internal/node/select.go` uses it
   only as a sort tiebreak. Add a floor (StorageClass parameter, sane default), fail closed
   with an actionable Event, and ship the alerting rule §13 asks for.
3. **The agent exits on a Node update conflict.** `internal/agent/preflight.go` `Run()` does a
   full `Nodes().Update` every 60s and `return`s the error, killing the DaemonSet pod. Use a
   patch and retry on conflict; a node annotation race must not CrashLoop the agent.
4. **The agent may never see host `/proc`.** It reads `/host/proc/filesystems` from a hostPath
   `/` mount; submount visibility through that bind is not guaranteed. If it is not visible,
   every node emits a false `NFSClientUnavailable` Warning every minute — worse than no check.
   Verify on a real cluster; if it fails, mount `/proc` explicitly like node-exporter does.
5. **`node.Select` rejects any tainted node**, including the node the scheduler already chose
   and recorded in `volume.kubernetes.io/selected-node`. Under `WaitForFirstConsumer` the
   consumer pod may tolerate that taint; provisioning then fails for a volume that would have
   worked. When the selected-node annotation is present, honour it.
6. **Chart version disagrees with its image tags.** `Chart.yaml` says `0.3.0` /
   appVersion `0.3.0`; `values.yaml` and the generator both pin `v0.1.0`. Decide the release
   version once and make the generator, chart, and values render it atomically.
7. **Ganesha D-Bus/Kerberos/rpcbind noise (`PROGRESS.md` known issue) has no evidence of being
   fixed.** `build/server/ganesha.conf` sets `Default_Log_Level = WARN` and nothing else.
   Either confirm from a real pod log that the noise is gone and record it, or silence it.

## 5. Missing scope for v0.3

- **`docs/modes.md` does not exist** and `README.md` links to it — a broken link on the front
  page. It is W3's stated DOCS deliverable: the workload table from `PLAN.md` §4 and the
  database-on-NFS warning with its reason (WiredTiger unsupported on remote filesystems;
  Postgres/SQLite fsync and locking hazards over NFS).
- **Docs do not cover** the `mountOptions` decision and why it is fixed at provision time
  (`nconnect=4` needs client kernel ≥5.3 — say so), the idle-server GC flags and default,
  the exact effective capability set, or how `fsGroup` behaves over NFS.
- **e2e covers none of W3.** `test/e2e/run.sh` has 9 checks, all shared-mode. Gate D needs
  hostpath, dedicated, GC and the database hint added.
- **Packaging acceptance is not wired into CI or the Makefile.** `test/packaging/acceptance.sh`
  takes `manifest|helm|kustomize|upgrade` and nothing runs it automatically.
- **No Kubernetes version matrix.** CI runs one unpinned kind image. `PLAN.md` §12 promises
  n-2 tested per minor and a clean install failure below the minimum; the chart has no
  `kubeVersion` and the controller does not check server version.
- **No `CONTRIBUTING.md`, `CODE_OF_CONDUCT.md`, or `SECURITY.md`.** §12 says day one.
- **No `test/bench/` or `docs/benchmarks.md`** — Gate E, blocked on hardware (§7).

## 6. Gates you must pass

Run these yourself. Paste real output into `PROGRESS.md`. A gate is not passed because a
subagent said so.

**GATE C (packaging).** On a fresh 3-node kind cluster, all four scenarios of
`test/packaging/acceptance.sh` pass **after** the B1–B3 resync: `manifest`, `helm`,
`kustomize`, `upgrade`. The upgrade scenario matters most — it already asserts stable fsid,
unchanged consumer UID and restart count, and no ESTALE across a server image upgrade. An
upgrade that breaks live volumes is a release blocker, never a known issue. Also assert that
each path installs the hostpath class and the agent DaemonSet, not just the controller.

**GATE D (modes).** Extend `test/e2e/run.sh` and prove, with output:

- a 3-replica StatefulSet on `local-rwx-hostpath` gets three separate volumes, each bound
  only after its pod is scheduled, each with the right `nodeAffinity`;
- dedicated-mode volumes get their own Deployment, Service, ClusterIP and NetworkPolicy, and
  are provably isolated — a pod that is not the volume's consumer cannot reach TCP/2049;
- dedicated resources are removed when the PVC goes away;
- idle-server GC removes the Deployment, Service and PDB after the last PV on a node is gone,
  and **does not fire** while one remains. Drive it with a short `--shared-server-gc-grace`;
- the database-label Event fires as a Warning and **provisioning still succeeds**.

**GATE E (benchmark).** Blocked on a real multi-node cluster. kind puts every "node" in one
Docker VM, so its cross-node latency is fiction. If no hardware appears, **publish nothing**,
leave `PLAN.md` §3 marked as prediction, and say so plainly in the final report. Do not
soften it into "approximate numbers".

## 7. Two open questions for the human — ask once, up front, together

1. **Confirm the name.** `PROGRESS.md` records `local-rwx` as a provisional lead decision
   after a timeout; the mockup says `@p10node/local-pwx`. It sets the module path, image
   names, StorageClass names and the `local-rwx.p10node.io` API group. Confirm before
   anything is published — renaming after a release strands users.
2. **Is a real ≥3-node cluster available for Gate E?** Ask now; do not block on the answer,
   just stop at Gate E if it never comes.

## 8. Rules

- **Never fabricate a result.** No number, no passing test, no subagent claim you have not
  seen the output of. If you did not run it, say you did not run it.
- **Verify every subagent report by re-running its key command yourself.** Their report is a
  claim; your run is the evidence.
- **Regenerate, never hand-edit `deploy/manifest/local-rwx.yaml`.** When the generator and a
  packaged copy disagree, the generator wins and the copies get resynced in the same commit.
- **Zero-config stays the product**: apply one manifest, create a RWX PVC, it works, no user
  input. Any change that breaks that is wrong regardless of what it adds.
- **Nothing outward-facing without explicit human approval**: no push, no tags, no publishing
  images or charts, no creating repos. Local commits on a local branch are expected.
- **Keep `PLAN.md` true.** §8 still shows a `cmd/agent/` binary that was implemented as an
  `--agent` flag on the controller; §11 still promises `docs/benchmarks.md` at v0.1.0. Fix
  the plan where reality disagrees and add a line to §14 Plan changelog each time.
- Run the W5 reviewer prompt against every diff before merging it. Treat any violation of the
  seven correctness rules as a blocker.
- Update `PROGRESS.md` after every gate so a fresh session can resume cold.

## 9. Suggested order

1. B5 baseline `make e2e` on merged main, so later failures are attributable.
2. B1–B4 integration resync + B4's Makefile fix. Re-run `make verify`, unit tests, e2e.
3. §4 source defects 1–7, each with a unit test.
4. §5 docs and community files.
5. Gate C: extend acceptance to assert the new objects, run all four scenarios, record.
6. Gate D: extend e2e with the five mode checks, run, record.
7. `PLAN.md` §10 risks answered item by item in `docs/risks.md` (the table exists — re-verify
   each row against what actually shipped), §14 changelog updated, `PROGRESS.md` gates
   checked off with raw output.
8. Gate E only if hardware exists. Otherwise report its absence plainly.

## 10. Definition of done

v0.3.0 is ready when: `make generate` produces no diff and all three install paths render
identical objects; all three modes work with e2e output to prove it; the upgrade test passes;
the runbook and migration commands have actually been executed; `docs/modes.md` exists;
`PLAN.md` §10 risks are answered item by item against shipped behaviour; and either real
benchmark numbers are published with a committed reproduction script, or the report states
plainly that no hardware was available and no numbers were produced.

Report at each gate: what landed, the command that proves it, what is next. When you need a
decision, ask one clear question with your recommendation attached.
