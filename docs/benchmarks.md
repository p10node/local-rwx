# Benchmarks

GATE_E_STATUS: NO_PUBLISHED_BENCHMARK
GATE_E_REASON: the hardware offered for measurement is three virtual machines on one physical host, so the cross-node rows would never leave that host and all three "local disk" write paths would contend on one device; those are the two facts agents/PLAN.md §3 rests on, so no number is published in this release.

**This release publishes no performance numbers.** Not because they are unflattering
— because they have not been measured on hardware that could support them.

## Why not

`agents/PLAN.md` §3 makes one structural argument: Longhorn's RWX data path is a strict
superset of ours, so the difference is whatever sits under the NFS server. Turning that
argument into numbers takes a cluster where two things are true:

- **The nodes are distinct machines.** Otherwise "consumer on a remote node" never
  crosses a network and the whole remote column is an artifact of the measurement.
- **The write path is a real local device, one per node.** The claim is *one local
  fsync* against Longhorn's *fsync on every replica*. Three guests sharing one host's
  disk queue measure that disk's contention, not either architecture.

Neither holds on a single-host virtual cluster, and neither holds in CI: kind runs its
nodes as containers on one Docker host, which is why no CI job can close this gate.

## What exists instead

- `test/bench/run.sh` is the complete harness. It measures whatever cluster the current
  kube context points at, prints every number, and writes them under `.tmp/bench/`.
- It **refuses to publish** unless the cluster qualifies: a non-rotational NVMe device on
  every node, low steal time, inter-node round trips above a floor that a single host
  cannot clear, and measured Longhorn comparison rows. `test/bench/README.md` states each
  threshold and the reason for it.
- `docs/spike-results.md` records development-environment observations from kind. They are
  labelled as such and must not be quoted as benchmark results.
- `docs/comparison.md` compares data paths and failure behaviour, which are structural
  facts, and deliberately publishes no latency or throughput figure.

## How this file becomes evidence

A qualifying `make bench` run overwrites this file with `GATE_E_HARDWARE`,
`GATE_E_RESULTS`, `GATE_E_RESULTS_SHA256` and `GATE_E_REPRODUCE`, and writes
`docs/benchmarks.csv` beside it. `hack/gate-e-guard.sh` then checks the numbers against
the committed results file rather than this declaration. Until that happens the guard
enforces the other half of the same rule: with this declaration in place, a tag is
allowed, but `README.md` and `docs/comparison.md` must contain no performance number for
it to pass. Prose may cite figures only once the evidence path passes.

See `docs/runbook.md`, "Gate E evidence for a tagged release".
