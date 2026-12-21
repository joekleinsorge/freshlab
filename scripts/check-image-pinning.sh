#!/usr/bin/env bash
set -euo pipefail

command -v rg >/dev/null || { echo 'Missing required tool: rg (ripgrep)' >&2; exit 1; }

if matches=$(rg --no-config --no-heading --no-line-number --only-matching \
  --glob '*.yaml' --glob '*.yml' --glob '!**/charts/**' \
  "image:[[:space:]]*['\"]?[^'\"[:space:]]+" .); then
  refs=$(printf '%s\n' "$matches" | sed -E "s/.*image:[[:space:]]*['\"]?([^'\"[:space:]]+).*/\1/" | sort -u)
else
  status=$?
  if ((status != 1)); then
    echo "Image reference scan failed (ripgrep exit $status)." >&2
    exit "$status"
  fi
  echo 'No image references found to check for digest pinning.'
  exit 0
fi

unpinned=()
while IFS= read -r ref; do
  [[ -z "$ref" ]] && continue
  [[ "$ref" == *'{{'* || "$ref" == *'${'* ]] && continue
  if [[ "$ref" != *@sha256:* ]]; then
    unpinned+=("$ref")
  fi
done <<< "$refs"

if ((${#unpinned[@]} == 0)); then
  echo "All discovered image references are digest-pinned."
  exit 0
fi

echo "Images not pinned by digest:"
printf ' - %s\n' "${unpinned[@]}"

if [[ "${FAIL_ON_UNPINNED_IMAGES:-false}" == "true" ]]; then
  exit 1
fi
