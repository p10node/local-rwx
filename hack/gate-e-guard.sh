#!/usr/bin/env bash
# Gate E guard. Fails closed.
#
# The rule is that a claim may never exceed its evidence -- not that a release
# must carry benchmarks. agents/PLAN.md §9 puts real-hardware benchmarks after v0.3,
# so a release that publishes no performance number needs no benchmark; a
# release that publishes one needs numbers a reader can re-derive, and no CI
# runner can produce those (kind shares one host, so its cross-node latency is
# fiction).
#
# docs/benchmarks.md is therefore mandatory either way, and says which of the
# two states this release is in:
#
#   GATE_E_STATUS: NO_PUBLISHED_BENCHMARK  + GATE_E_REASON, no evidence fields,
#                                            and no performance number anywhere
#                                            a reader would take as a claim
#   otherwise                              + GATE_E_HARDWARE, GATE_E_RESULTS,
#                                            GATE_E_RESULTS_SHA256 and
#                                            GATE_E_REPRODUCE, all checkable
#
# With no evidence file at all it refuses, which is the point: silence about
# benchmarks is not the same as declaring that none are published.
set -euo pipefail

# GATE_E_ROOT and GATE_E_EVIDENCE exist so the guard's own tests can exercise it
# against fixture trees. A release run sets neither.
root=${GATE_E_ROOT:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}
evidence=${GATE_E_EVIDENCE:-$root/docs/benchmarks.md}

fail() { printf 'GATE_E_BLOCKED: %s\n' "$*" >&2; exit 1; }

field() {
  local key=$1
  sed -n "s/^${key}:[[:space:]]*//p" "$evidence" | head -1
}

[ -f "$evidence" ] || fail "no Gate E evidence at ${evidence#"$root"/}; a release must either publish owner-measured hardware results or declare 'GATE_E_STATUS: NO_PUBLISHED_BENCHMARK' with a reason. See 'Gate E evidence for a tagged release' in docs/runbook.md"

hardware=$(field GATE_E_HARDWARE)
results=$(field GATE_E_RESULTS)
checksum=$(field GATE_E_RESULTS_SHA256)
reproduce=$(field GATE_E_REPRODUCE)
status=$(field GATE_E_STATUS)

# Files a reader takes as a release claim. docs/benchmarks.md itself is excluded
# because that is the file being classified, and agents/PLAN.md is a design document
# whose §3 table is labelled as predictions rather than results.
claim_surface=(README.md docs/comparison.md)

# Shapes a benchmark claim takes: reported percentiles, a latency figure with a
# sub-second unit, a throughput figure, or an "N times faster" ratio. Durations
# in seconds are excluded on purpose -- a kubectl --timeout=120s in a quickstart
# is not a performance claim.
claim_pattern='\bp(50|95|99)\b|[0-9]([0-9.]*)?[[:space:]]*(µs|us|ms|ns)\b|\b(IOPS|iops)\b|[0-9][[:space:]]*[MG]i?B/s|[0-9]+[[:space:]]*[x×][[:space:]]*(faster|slower)'

if [ "$status" = NO_PUBLISHED_BENCHMARK ]; then
  reason=$(field GATE_E_REASON)
  [ -n "$reason" ] || fail "GATE_E_STATUS is NO_PUBLISHED_BENCHMARK but no GATE_E_REASON explains why; a reader must be able to see what is missing"

  # Half-evidence is worse than none: it looks measured and is not checked.
  for pair in "GATE_E_HARDWARE:$hardware" "GATE_E_RESULTS:$results" "GATE_E_RESULTS_SHA256:$checksum" "GATE_E_REPRODUCE:$reproduce"; do
    key=${pair%%:*}
    value=${pair#*:}
    [ -z "$value" ] || fail "GATE_E_STATUS is NO_PUBLISHED_BENCHMARK but $key is also set; remove the evidence fields or publish complete evidence"
  done
  [ ! -e "$root/docs/benchmarks.csv" ] || fail "GATE_E_STATUS is NO_PUBLISHED_BENCHMARK but docs/benchmarks.csv exists; a committed results file is a published claim"
  if grep -Eq "$claim_pattern" "$evidence"; then
    fail "GATE_E_STATUS is NO_PUBLISHED_BENCHMARK but ${evidence#"$root"/} still carries a performance number"
  fi

  for path in "${claim_surface[@]}"; do
    [ -f "$root/$path" ] || continue
    if grep -Eq "$claim_pattern" "$root/$path"; then
      fail "$path publishes a performance number while GATE_E_STATUS is NO_PUBLISHED_BENCHMARK; measure it on qualifying hardware or remove the claim ($(grep -En "$claim_pattern" "$root/$path" | head -1))"
    fi
  done

  printf 'GATE_E_NO_CLAIM_PASS %s\n' "$reason"
  exit 0
fi

[ -z "$status" ] || fail "GATE_E_STATUS is $status; the only recognized value is NO_PUBLISHED_BENCHMARK"

for pair in "GATE_E_HARDWARE:$hardware" "GATE_E_RESULTS:$results" "GATE_E_RESULTS_SHA256:$checksum" "GATE_E_REPRODUCE:$reproduce"; do
  key=${pair%%:*}
  value=${pair#*:}
  [ -n "$value" ] || fail "$evidence is missing a $key line"
done

# Reject the shapes that let unmeasured evidence look measured.
printf '%s\n' "$hardware" | grep -Eqi '\b(tbd|todo|tba|xxx|placeholder|example|fake|simulated|synthetic|estimated|projected|kind|docker desktop|colima|minikube|single[- ]host|one host)\b' &&
  fail "GATE_E_HARDWARE describes $hardware, which is not authorized multi-node physical hardware"

nodes=$(printf '%s\n' "$hardware" | grep -Eo '[0-9]+[[:space:]]*(physical[[:space:]]*)?nodes?' | grep -Eo '^[0-9]+' | head -1 || true)
[ -n "$nodes" ] || fail "GATE_E_HARDWARE must state a node count, such as '3 physical nodes, ...'"
[ "$nodes" -ge 3 ] || fail "GATE_E_HARDWARE reports $nodes node(s); cross-node numbers need at least 3"

for path in "$results" "$reproduce"; do
  case $path in
    /*|*..*) fail "GATE_E path $path must be repository-relative and must not escape the tree" ;;
  esac
  [ -f "$root/$path" ] || fail "GATE_E references $path, which is not committed"
done
[ -x "$root/$reproduce" ] || fail "GATE_E_REPRODUCE $reproduce is not executable; a reader must be able to run it"
[ -s "$root/$results" ] || fail "GATE_E_RESULTS $results is empty"

actual=$(shasum -a 256 "$root/$results" 2>/dev/null | cut -d' ' -f1)
[ -n "$actual" ] || actual=$(sha256sum "$root/$results" | cut -d' ' -f1)
[ "$actual" = "$checksum" ] || fail "GATE_E_RESULTS_SHA256 is $checksum but $results hashes to $actual"

printf 'GATE_E_OWNER_EVIDENCE_PASS %s\n' "$actual"
