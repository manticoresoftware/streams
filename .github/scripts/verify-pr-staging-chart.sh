#!/usr/bin/env bash
set -euo pipefail

# Check the ordinary chart, with no special staging overrides.
tag=$(awk '/^appVersion:/ { print $2; exit }' helm-chart/Chart.yaml)
version=$(awk '/^version:/ { print $2; exit }' helm-chart/Chart.yaml)
[[ "$tag" =~ ^[0-9]+\.[0-9]+\.[0-9]+-g?[0-9a-f]+$ && "$tag" == "$version" ]] || {
  echo "Invalid or unmaterialized chart version: $version / $tag" >&2
  exit 1
}
helm lint helm-chart >/dev/null
rendered=$(mktemp)
trap 'rm -f "$rendered"' EXIT
helm template pr12-staging helm-chart --kube-version v1.32.5 > "$rendered"
for component in ui ui-nginx scaler; do
  grep -Fq "image: ghcr.io/manticoresoftware/streams/${component}:${tag}" "$rendered" || {
    echo "Chart does not select ${component}:${tag}" >&2
    exit 1
  }
done

# Check repository AND tag for each of the dynamically created containers.
process=$(helm template pr12-staging helm-chart --kube-version v1.32.5 \
  --show-only templates/configmap-ui.yaml |
  awk '/^  process\.json: \|/ { reading=1; next } reading && /^  [^ ]/ { exit } reading { print }')
for pair in worker:worker manticore:manticore rulesChecker:rules_checker; do
  key=${pair%%:*}
  component=${pair#*:}
  jq -e --arg key "$key" --arg repo "ghcr.io/manticoresoftware/streams/$component" \
    --arg tag "$tag" '.[$key].image | .repository == $repo and .tag == $tag' \
    <<< "$process" >/dev/null
done
echo "All six chart image references resolve to $tag"
