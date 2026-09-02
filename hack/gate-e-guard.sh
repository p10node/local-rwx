#!/usr/bin/env bash
# Gate E owner-evidence guard. Fails closed.
#
# Gate E requires benchmark numbers measured on real multi-node hardware. kind
# shares one host, so its cross-node latency is fiction. Nothing about that is
# checkable from source alone, so this guard demands committed evidence that a
# reader can re-derive: a results file, its checksum, the hardware it ran on, and
# the script that reproduces it. With no evidence file at all it refuses, which
# is the point -- a tag must not publish benchmark-backed claims the project
# cannot support.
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

[ -f "$evidence" ] || fail "no Gate E evidence at ${evidence#"$root"/}; a release cannot publish benchmark-backed claims without hardware results measured by the owner. See 'Gate E evidence for a tagged release' in docs/runbook.md"

hardware=$(field GATE_E_HARDWARE)
results=$(field GATE_E_RESULTS)
checksum=$(field GATE_E_RESULTS_SHA256)
reproduce=$(field GATE_E_REPRODUCE)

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
