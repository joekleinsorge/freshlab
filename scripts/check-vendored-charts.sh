#!/usr/bin/env bash
# Every Helm dependency must be vendored in Git at exactly the version that
# Chart.yaml declares. Argo CD renders whatever archive is committed under
# charts/, so a Chart.yaml bump without its archive (e.g. Renovate, which
# cannot commit *.tgz) silently keeps deploying the old chart.
set -euo pipefail

cd "$(git rev-parse --show-toplevel)"

tracked="$(git ls-files -- '*/charts/*.tgz')"
failures=()

for chart_yaml in $(git ls-files -- '*/*/Chart.yaml' | grep -v '/charts/'); do
  dir="$(dirname "$chart_yaml")"
  # Dependencies use the simple "- name: / version:" layout throughout the repo.
  while read -r name version; do
    [[ -z "$name" ]] && continue
    want="$dir/charts/$name-$version.tgz"
    have="$(grep -E "^$dir/charts/$name-v?[0-9][^/]*\.tgz$" <<< "$tracked" || true)"
    if [[ "$have" != "$want" ]]; then
      failures+=("$dir: $name $version declared; tracked: ${have//$'\n'/, }")
    fi
  done < <(awk '
    /^dependencies:/ { in_deps = 1; next }
    in_deps && /^[^[:space:]#-]/ { in_deps = 0 }
    in_deps && /^[[:space:]]*- name:/ { name = $3 }
    in_deps && /^[[:space:]]+version:/ { print name, $2 }
  ' "$chart_yaml")
done

if ((${#failures[@]} == 0)); then
  echo "All Helm dependencies are vendored at their declared versions."
  exit 0
fi

echo "Helm dependencies not vendored at their declared version (run 'helm dependency update <dir>' and 'git add -f <dir>/charts/*.tgz'):"
printf ' - %s\n' "${failures[@]}"
exit 1
