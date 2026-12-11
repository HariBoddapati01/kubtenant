#!/usr/bin/env bash
# Fail if the hand-written ClusterRole in the Helm chart drifts from the
# controller-gen output in config/rbac/role.yaml. Both are normalized (rules
# sorted, lists sorted) before comparison so formatting differences don't count.
set -euo pipefail

cd "$(dirname "$0")/.."

normalize() {
  python3 - "$@" <<'PY'
import json, sys, yaml

def norm_rule(rule):
    return {k: sorted(v) for k, v in rule.items() if v}

def main(path, kind_filter):
    with open(path) as f:
        docs = [d for d in yaml.safe_load_all(f) if d]
    roles = [d for d in docs if d.get("kind") == kind_filter]
    if len(roles) != 1:
        sys.exit(f"{path}: expected exactly one {kind_filter}, found {len(roles)}")
    rules = sorted((norm_rule(r) for r in roles[0]["rules"]), key=json.dumps)
    print(json.dumps(rules, indent=2, sort_keys=True))

main(sys.argv[1], "ClusterRole")
PY
}

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

helm template kubtenant charts/kubtenant --set leaderElection.enabled=false --show-only templates/rbac.yaml > "$tmp/chart.yaml"
normalize config/rbac/role.yaml > "$tmp/generated.json"
normalize "$tmp/chart.yaml" > "$tmp/chart.json"

if ! diff -u "$tmp/generated.json" "$tmp/chart.json"; then
  echo "::error::charts/kubtenant/templates/rbac.yaml ClusterRole rules differ from config/rbac/role.yaml; update the chart to match the generated role" >&2
  exit 1
fi
echo "chart ClusterRole matches config/rbac/role.yaml"
