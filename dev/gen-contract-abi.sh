#!/usr/bin/env bash
set -euo pipefail

if (($# > 1)); then
  printf 'usage: bash dev/gen-contract-abi.sh [FWSS_ABI_DIR]\n' >&2
  exit 2
fi

root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
src=${1:-$work}
contracts=(PDPVerifier FilecoinWarmStorageService FilecoinWarmStorageServiceStateView)
if (($# == 0)); then
  rev=$(<"$root/dev/fwss.rev")
  base=https://raw.githubusercontent.com/FilOzone/filecoin-services/$rev/service_contracts/abi
  for contract in "${contracts[@]}"; do
    curl -fsSL "$base/$contract.abi.json" -o "$src/$contract.abi.json"
  done
fi

jq -n \
  --slurpfile pdp "$src/PDPVerifier.abi.json" \
  --slurpfile fwss "$src/FilecoinWarmStorageService.abi.json" \
  --slurpfile view "$src/FilecoinWarmStorageServiceStateView.abi.json" '
  def pick($kind; $names):
    . as $abi | [$names[] as $name |
      $abi | map(select(.type == $kind and .name == $name)) |
      if length == 1 then .[0] else error("expected one \($kind) named \($name), got \(length)") end];
  {contracts: {
    "PDPVerifier.sol:PDPVerifier": {abi: ($pdp[0] |
      pick("event"; ["DataSetCreated", "NextProvingPeriod", "PiecesAddedV2", "PossessionProven", "ProofFeePaid"]) +
      pick("function"; ["FIL_CLEANUP_DEPOSIT", "addPieces", "calculateProofFee", "createDataSet", "dataSetLive", "findPieceIds",
        "getChallengeFinality", "getChallengeRange", "getDataSetLeafCount", "getDataSetListener", "getDataSetStorageProvider",
        "getNextChallengeEpoch", "getPieceCid", "getRandomness", "getScheduledRemovals", "nextProvingPeriod", "provePossession"]) +
      pick("error"; ["DataSetNotLive"]))},
    "FilecoinWarmStorageService.sol:WarmStorage": {abi: ($fwss[0] |
      pick("event"; ["PieceAdded", "DataSetCreated", "FaultRecord"]) +
      pick("function"; ["viewContractAddress", "clientNonces", "getDataSet"]))},
    "FilecoinWarmStorageServiceStateView.sol:StateView": {abi: ($view[0] |
      pick("function"; ["getPDPConfig", "provenPeriods", "provenThisPeriod", "provingActivationEpoch", "provingDeadline"]))}
  }}' > "$work/contracts.json"

cd -- "$root"
mv -- "$work/contracts.json" internal/protocol/contractevents/contracts.json
go generate ./internal/protocol/contractevents
