# Gate E benchmark harness

One command produces the evidence Gate E needs, or refuses and says why.

```sh
make bench           # measure and, if the hardware qualifies, publish
make bench-smoke     # fast harness check; never publishes
```

## What it refuses, and why

Publishing is fail-closed. `test/bench/run.sh` writes `docs/benchmarks.md` only when the
cluster can support the claim the numbers would make. Three things disqualify it, checked in
step 0 before anything is measured:

| Check | Why it matters |
|---|---|
| A non-rotational NVMe device on every node | The product's claim is *one local fsync* against Longhorn's *fsync on every replica*. On network block storage the "local" fsync is already a network round trip, so the write row measures nothing real. |
| Steal time at or below 1% | The deliverable is p99. On a shared or burstable vCPU, p99 measures the neighbours. |
| Inter-node round trip at or above 0.03ms | Below that the nodes are certainly sharing a host, and "cross-node" traffic never leaves the box. That is kind with extra steps. |

Virtual machines pass if all three hold. Bare metal removes all three at once.

**The round-trip check is a floor, not a proof of separate machines.** Measured on three
KVM guests on one physical host: 0.47ms between guests, comfortably above the floor, while
the two disk checks correctly disqualified the cluster. The check catches co-located
*containers*, which is what kind is; it cannot see through a hypervisor's virtual network.
Nothing running inside a guest can, so co-location is the one qualification the operator has
to assert honestly in `GATE_E_HARDWARE` — and `hack/gate-e-guard.sh` rejects a description
that admits to a single host.

It also refuses to publish without the Longhorn rows: a comparison that measures only our own
side is not a comparison.

When it refuses it still runs, still prints every number, and writes them to
`.tmp/bench/<timestamp>/`. Those results are for your own use — do not quote them anywhere.

## What it measures

- fio 4k randread, 4k randwrite and 1M seqread, at concurrency 1 and 32, reporting p50/p95/p99
  in microseconds. Never averages.
- Every job twice: **cold**, after `drop_caches` on both the client node and the data node, and
  **warm** immediately after. The warm row is where local-rwx and Longhorn should be equal, and
  it gets published rather than hidden.
- A metadata pass: create 100k small files, then walk them cold and warm.
- Matrix: hostPath (ceiling) · local-path (RWO floor) · local-rwx shared · Longhorn RWX
  3-replica · Longhorn RWX 1-replica. The 1-replica row separates NFS overhead from replication
  cost and is what makes the comparison honest.
- RWX rows are measured with the consumer **on the data node** and **on another node**.
  hostPath and the RWO class are node-local by construction, so they have a local row only.

`mode: dedicated` is descoped from the supported surface and is not measured.

### IO is buffered on purpose

The client page cache is the thing under test. `O_DIRECT` would erase the warm row entirely,
which is the row that shows where we *do not* win. Because buffered IO makes an async queue
depth meaningless, concurrency is expressed as parallel jobs (`--numjobs`), not `--iodepth`.
`agents/PLAN.md` §3 says "iodepth 1 and 32"; the number of concurrent readers is preserved, the
mechanism is not.

## Prerequisites on the cluster

- 3 or more nodes, root available (the harness runs a privileged pod to drop caches)
- `nfs-common` or `nfs-utils` on every node
- Longhorn installed, with `open-iscsi` on every node
- roughly 100GB free per node
- outbound network from pods: the bench pods `apk add fio` at start. Set
  `LOCAL_RWX_BENCH_IMAGE` to a prebuilt image with fio if your nodes are offline.

## Output

- `.tmp/bench/<timestamp>/results.csv` — every measurement
- `.tmp/bench/<timestamp>/facts.txt` — node hardware, kernel, disks, steal time, inter-node RTT
- `.tmp/bench/<timestamp>/fio/*.json` — raw fio output
- on a qualifying run: `docs/benchmarks.csv` and `docs/benchmarks.md`, then `make gate-e` is
  run automatically and must pass

## After a successful run

The generated `docs/benchmarks.md` carries the four `GATE_E_*` fields the release guard checks.
Read the hardware line before committing it: the guard rejects `kind` and `simulated`, but it
cannot detect a description that is merely flattering. If the nodes are VMs, the line must say
so.

If the measured numbers contradict `agents/PLAN.md` §3's predictions, correct §3 and add a §14
changelog entry. The predictions are predictions; the table's credibility is the point.
