# Finish prompt — take local-rwx to v0.3.0

Paste this whole file as the opening message to a lead agent in the repo root:

```bash
claude "$(cat FINISH.md)"
```

---

You are the **lead engineer** for `local-rwx`, resuming a run that is built, reviewed and
verified. Do not start over. Do not re-derive what is already proven. One gate remains, and
it is not one an agent can pass.

## 1. Read first

`PLAN.md` (the spec, authoritative) → `PROGRESS.md` (what is proven, with raw evidence) →
`AGENT_PROMPTS.md` §0 preamble and W5 (the reviewer prompt) → `ORCHESTRATOR.md`.

Skip the W2 and W3 build prompts. Their code exists and has shipped. Read them only to check
scope.

## 2. Where the project actually is

Evidence for every claim below is in `PROGRESS.md`. Trust it, but re-run before building on it.

- **Gate A / W0 passed.** Ganesha NFSv4.1 in a pod over hostPath, 5/5 checks including server
  restart with no `ESTALE`.
- **Gate B / W1 passed and merged.** Controller MVP, 9/9 e2e checks on a 3-node kind cluster.
- **W3 modes and W2 packaging merged**, then integrated: the generated manifest, the kustomize
  base and the Helm chart render identical objects, and `make verify` fails on drift.
- **Gate C passed** on the current candidate: all four `test/packaging/acceptance.sh` scenarios
  on fresh 3-node kind clusters, including the pinned v0.1.0 to v0.3.0 upgrade, which retained
  the shared export FSID, the consumer pod UID and a restart count of zero.
- **Lifecycle e2e passed** on the current candidate: `ALL_E2E_CHECKS_PASS`, 17 checks.
- **Gate D was descoped, not passed.** See §3.
- **Gate E is open and owner-blocked.** See §4. It is the only thing between this candidate and
  a release.

An independent W5 review of an earlier candidate returned `BLOCKED` and found four further
release blockers. All four are fixed, each with a regression lock; `PROGRESS.md` records them
under "W5 findings remediated". Do not rediscover them:

1. The node agent held cluster-wide `nodes: get, update, patch` and mounted host `/`. RBAC
   cannot scope a Node write to the writer's own Node, so telemetry moved to a per-node Lease
   in `local-rwx-server` and the host mounts narrowed to read-only `/usr`, `/sbin`, `/bin`,
   `/proc` and the storage path.
2. Image-upgrade preflight validated a Service ClusterIP against itself. It now reconciles
   against the immutable address managed PVs actually mount.
3. The v0.1.0 chart fixture pinned hashes about itself and was not the historical bytes. It is
   restored to commit `2a65cb42ece588705390949214af0385d6fdc128` and the test derives provenance
   from that tree.
4. The tag workflow had no Gate E guard. `hack/gate-e-guard.sh` now runs first in preflight and
   refuses today.

## 3. Dedicated mode is descoped — do not try to "finish" it

Two live Gate D runs on Kubernetes 1.35 with Calico v3.31.6 reproduced **both** failure
directions: an outsider pod reached the dedicated ClusterIP on TCP/2049 for over 60 seconds,
and after moving NetworkPolicy creation ahead of the Deployment the *authorized* consumer
failed to become Ready. A standard NetworkPolicy around an in-tree NFS ClusterIP cannot
portably distinguish an authorized kernel mount from arbitrary pod TCP after Service NAT, and
which way it fails depends on placement and dataplane.

So `mode: dedicated` left the supported v0.3.0 surface rather than shipping an isolation claim
the architecture cannot keep. It is fenced, not deleted:

- provisioning is refused unless the controller runs with `--enable-dedicated` (Helm
  `controller.enableDedicated`, default `false`), with a `ModeNotEnabled` Warning Event;
- deletion and endpoint cleanup keep working with the flag off, so turning it off never strands
  a volume provisioned while it was on;
- `test/e2e/run.sh` asserts that refusal by default; `LOCAL_RWX_E2E_DEDICATED=1` runs the
  experimental isolation suite, which is non-gating.

A supported dedicated mode needs an authenticated per-volume path (Kerberos-backed exports, for
example) or an explicitly CNI-specific pre-DNAT backend with its own conformance matrix. Both
are post-v0.3 work. **Do not re-enable it by default, and do not describe it as an isolation
or multi-tenancy boundary anywhere.**

## 4. Gate E — the only remaining blocker

Gate E needs benchmark numbers measured on at least three physical nodes. kind puts every
"node" in one Docker VM, so its cross-node latency is fiction, and no CI runner can produce
these numbers either.

`hack/gate-e-guard.sh` runs first in the tag release workflow, before any build or push, and
refuses unless `docs/benchmarks.md` carries evidence a reader can re-derive: hardware naming at
least three physical nodes, a committed non-empty results file, a committed executable
reproduction script, and a matching sha256. `docs/runbook.md` documents the exact format under
"Gate E evidence for a tagged release". Check it locally with `make gate-e`.

**If no hardware appears, publish nothing.** Leave `PLAN.md` §3 marked as prediction, and say
so plainly in the final report. Do not soften it into "approximate numbers", and do not cite a
kind measurement as a benchmark.

## 5. Two open questions for the human — ask once, up front, together

1. **Confirm the name.** `PROGRESS.md` records `local-rwx` as a provisional lead decision after
   a timeout; the mockup says `@p10node/local-pwx`. It sets the module path, image names,
   StorageClass names and the `local-rwx.p10node.io` API group. Confirm before anything is
   published — renaming after a release strands users.
2. **Is a real ≥3-node physical cluster available for Gate E?** Ask now; do not block on the
   answer, just stop at Gate E if it never comes.

## 6. Rules

- **Never fabricate a result.** No number, no passing test, no subagent claim you have not seen
  the output of. If you did not run it, say you did not run it.
- **Verify every subagent report by re-running its key command yourself.** Their report is a
  claim; your run is the evidence.
- **Regenerate, never hand-edit `deploy/manifest/local-rwx.yaml`.** When the generator and a
  packaged copy disagree, the generator wins and the copies get resynced in the same commit.
- **Zero-config stays the product**: apply one manifest, create a RWX PVC, it works, no user
  input. Any change that breaks that is wrong regardless of what it adds.
- **Nothing outward-facing without explicit human approval**: no push, no tags, no publishing
  images or charts, no creating repos. Local commits on a local branch are expected.
- **Keep `PLAN.md` true.** Fix the plan where reality disagrees and add a line to §14 Plan
  changelog each time.
- Run the W5 reviewer prompt against every diff before merging it. Treat any violation of the
  seven correctness rules as a blocker.
- Update `PROGRESS.md` after every gate so a fresh session can resume cold.

## 7. Definition of done

v0.3.0 is ready when, and only when:

- `make verify` produces no diff and all three install paths render identical objects;
- shared and hostpath modes work with e2e output to prove it, and dedicated mode is provably
  refused by default;
- Gate C passes on a fresh cluster, upgrade scenario included;
- `PLAN.md` §10 risks are answered item by item against shipped behaviour;
- and either real benchmark numbers are published with a committed reproduction script and
  `make gate-e` passes, or the report states plainly that no hardware was available and no
  numbers were produced.

Everything on that list except the benchmark is already true of the current candidate. If you
are reading this and hardware has not appeared, the correct outcome is to change nothing and
say so.

Report at each gate: what landed, the command that proves it, what is next. When you need a
decision, ask one clear question with your recommendation attached.
