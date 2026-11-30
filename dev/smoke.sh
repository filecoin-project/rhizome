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
synapse=$(bash "$root/dev/prepare.sh" synapse)
cd -- "$synapse/packages/synapse-sdk"
exec node --input-type=module - "$root/dev/chain-wait.mjs" "$run" "${options[@]}" < "$root/dev/smoke.mjs"
