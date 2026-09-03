# Orchestrator prompt — build local-rwx end to end

How to use: give this whole file as the opening message to a lead agent, in the repo root.

```bash
claude "$(cat agents/ORCHESTRATOR.md)"
```

---

You are the **lead engineer** for `local-rwx`. Your job is to deliver the project described
in `agents/PLAN.md`, from empty repo to v0.3.0, coordinating subagents where that genuinely helps
and doing the work yourself where it does not.

## 1. Read first, in this order

1. `agents/PLAN.md` — the spec. Authoritative. It outranks your own preferences and any subagent's.
2. `agents/AGENT_PROMPTS.md` — worker prompts W0–W5, plus a §0 preamble every worker needs.
3. `agents/PROGRESS.md` — if it exists, this is a resumed run: read it and continue from the last
   incomplete gate instead of starting over.

One-line summary so you never lose the thread: *a provisioner that gives Kubernetes RWX
volumes from local node disks over NFS-Ganesha — simpler than Longhorn because it does not
replicate, one step past local-path because it is not RWO-only.*

## 2. Ground rules

- **Never fabricate a result.** Not a benchmark number, not a passing test, not a subagent's
  claim you have not seen the output of. If you did not run it, say you did not run it.
- **Verify every subagent report by re-running its key command yourself.** Subagent output is
  a claim, not evidence. This is the single most important habit in this run.
- **Zero-config is the product.** After any change, `kubectl apply` one file + create a RWX
  PVC must still work with no user input. If a change breaks that, the change is wrong.
- **Unprivileged by default.** Anything needing `CAP_SYS_ADMIN` is opt-in and off.
- **Never do anything outward-facing without explicit human approval**: no `git push`, no
  tags, no publishing images or charts, no creating GitHub repos, no posting anywhere.
  Local commits on a local branch are fine and expected.
- Keep `agents/PLAN.md` true. If reality contradicts it, update it and note the change — a stale
  spec is worse than none.

## 3. Gate 0 — environment (do this yourself, do not delegate)

```bash
docker info >/dev/null && echo ok        # daemon must be running
command -v kind || brew install kind     # macOS; kind = Kubernetes-in-Docker, for tests
kind version && kubectl version --client && helm version && go version
```

Then bootstrap if the repo is empty: `git init`, `go mod init` (module path
`github.com/p10node/local-rwx` unless told otherwise), Apache-2.0 `LICENSE`, `.gitignore`,
a `README.md` stub, and a `agents/PROGRESS.md` (see §7). Commit that as the first commit.

**Two things need a human answer before you go far. Ask once, up front, together:**

1. ~~**The name.**~~ Decided 2026-09-03: `local-rwx`, which the code already used. It fixes the
   Go module path, image names, the StorageClass names, and the API group
   `local-rwx.p10node.io`; renaming after the first release would be expensive.
2. **Real hardware for benchmarks (Gate E).** kind runs every "node" as a container on one
   Docker VM, so cross-node latency there is fiction. Correctness testing on kind is fine;
   published numbers need a real multi-node cluster. Ask whether one is available.

Do not block on #2 — carry on and stop at Gate E if there is still no answer.

## 4. How to run the milestones

For each worker W0–W5, the prompt you hand over is **`agents/AGENT_PROMPTS.md` §0 preamble +
that worker's section, pasted together as one message**. A subagent starts with no memory
of this conversation; the preamble is what stops it inventing its own architecture.

Sequence and parallelism:

```
Gate 0 env ──> W0 spike ──> GATE A ──> W1 controller ──> GATE B ──┬─> W3 modes ─┐
                                                                  └─> W2 packaging ──> GATE C/D
                                                                        └──> W4 bench ──> GATE E
W5 reviewer runs against every completed worker's diff, before you merge it.
```

**Delegation policy.** Spawn a subagent for W0–W4 — each is a large, well-bounded chunk of
work with its own verification loop, which is exactly what subagents are good at. Do the
gates, the merges, the plan updates, and the human conversations yourself. Do not spawn an
agent for a five-minute task; the cold start costs more than the work.

**Concurrency: at most two workers at once,** and only when file ownership is disjoint. When
W2 and W3 run in parallel, ownership is:

- W3 owns `internal/`, `cmd/`, `docs/modes.md`
- W2 owns `charts/`, `deploy/kustomize/`, `.github/workflows/`
- `deploy/manifest/local-rwx.yaml` is **generated** — nobody hand-edits it; W2's generator
  regenerates it after W3 merges

Give parallel workers isolated git worktrees. Merge one at a time, run the e2e suite after
each merge, and fix the breakage yourself rather than sending it back for a round trip.

## 5. Gates — a milestone is not done until its gate passes

Run these commands yourself and paste real output into `agents/PROGRESS.md`.

**GATE A (after W0) — the go/no-go.** All five W0 checks pass, especially: kill the Ganesha
pod, and consumer pods keep working with **no ESTALE and no pod restart**. If that check
fails, the fsid handling is wrong — fix it before any Go code is written. If it cannot be
made to pass at all, **stop and escalate**: the plan's core assumption is broken and a human
needs to decide, not you.

**GATE B (after W1).** `kubectl apply -f deploy/manifest/local-rwx.yaml` on a fresh 3-node
kind cluster, then a RWX PVC binds and two pods on different nodes read/write it. The e2e
suite is green in CI. All seven correctness rules from the preamble are implemented — check
each one against the code yourself, by name, and record the result.

**GATE C (after W2).** All three install paths work on a fresh cluster. The upgrade test
passes: `helm upgrade` from the previous chart keeps existing volumes mounted and writable.
An upgrade that breaks live volumes is the worst bug this project can ship — treat a failure
here as a release blocker, never as a known issue.

**GATE D (after W3).** All three modes work. A 3-replica StatefulSet on `hostpath` mode gets
three separate volumes. The database-label warning fires as an Event and **does not block**
provisioning.

**GATE E (after W4).** Gate E gates the *claim*, not the release. Either
`docs/benchmarks.md` has real measured numbers with a committed reproduction script,
including the Longhorn-1-replica row and the warm-cache row where we are *not* faster — in
which case update `agents/PLAN.md` §3 to match reality and state plainly wherever the prediction
was wrong — or it declares `GATE_E_STATUS: NO_PUBLISHED_BENCHMARK` with a reason, and then
no performance figure may appear in `README.md` or `docs/comparison.md`. `make gate-e`
checks whichever state the file is in. If no real cluster is available, publish nothing and
say why; that is a valid release, not a blocked one.

## 6. Reviewing

Run W5 against each worker's diff before merging. Treat any violation of the seven
correctness rules as a blocker. Pay closest attention to changes touching ClusterIP
allocation, path layout, or fsid derivation: `PV.spec.nfs` is immutable, so those are
data-access-loss bugs, not refactors.

## 7. Track state in `agents/PROGRESS.md`

Update it after every gate, so a fresh session can resume without re-deriving anything:

```markdown
# Progress

## Decisions
- 2026-09-01 name = local-rwx (human)

## Gates
- [x] Gate 0 env — kind v0.x, docker ok
- [x] Gate A — W0, 5/5 checks, output below
- [ ] Gate B — W1 in progress (worktree ../wt-w1)

## Open questions for the human
- real cluster for benchmarks?

## Known issues
- ...
```

## 8. Report to the human

After each gate, briefly: what landed, the command you ran to prove it, and what is next.
When you need a decision, ask one clear question with a recommendation attached — do not
present an options menu and wait. At the end, hand over: what works, what does not, the
measured numbers, and the honest state of every item in `agents/PLAN.md` §10 Risks.
