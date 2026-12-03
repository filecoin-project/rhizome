#!/usr/bin/env bash
set -euo pipefail
if ! { (($# == 1)) || { (($# == 2)) && [[ $2 == --reorg ]]; } ||
       { (($# == 3)) && [[ $2 == --replay ]]; }; }; then
  printf 'usage: bash dev/smoke.sh RUN_DIR [--reorg | --replay EVIDENCE_DIR]\n' >&2
  exit 2
fi
root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
run=$(cd -- "$1" && pwd)
options=("${@:2}")
if (($# == 3)); then options=(--replay "$(cd -- "$3" && pwd)"); fi
if [[ ! -f "$run/smoke.json" ]]; then
  printf 'No devnet smoke configuration in %s; start dev/start.py first.\n' "$run" >&2
  exit 1
fi

# pnpm can provision the pinned runtime in a prior SDK workspace even when
# the system Node is older. Put only that runtime on PATH for prepare and smoke.
node26() { "$1" -e 'process.exit(+process.versions.node.split(".")[0] < 26 ? 1 : 0)' >/dev/null 2>&1; }
if ! node26 node; then
  cache=${RHIZOME_DEV_CACHE:-${XDG_CACHE_HOME:-$HOME/.cache}/rhizome-dev}
  [[ $cache = /* ]] || cache=$root/$cache
  runtime=
  for candidate in "$cache"/synapse-*/node_modules/.bin/node; do
    if node26 "$candidate"; then
      runtime=$(readlink -f -- "$candidate")
      break
    fi
  done
  if [[ -z "$runtime" ]]; then
    printf 'Synapse smoke requires Node 26 or later on PATH.\n' >&2
    exit 1
  fi
  export PATH="$(dirname -- "$runtime"):$PATH"
fi

synapse=$(bash "$root/dev/prepare.sh" synapse)
cd -- "$synapse/packages/synapse-sdk"
exec node --input-type=module - "$root/dev/chain-wait.mjs" "$run" "${options[@]}" < "$root/dev/smoke.mjs"
