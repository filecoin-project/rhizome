#!/usr/bin/env bash
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."
root=$PWD
cache=${RHIZOME_DEV_CACHE:-${XDG_CACHE_HOME:-$HOME/.cache}/rhizome-dev}

# The Anvil recipe's Skiff helper rejects any other Curio revision. Do not
# change it (or the developer's extern branches) to bypass that check.
anvil_rev=0fafabdd35392d415cdca121c94f7d15a59cdad3
curio_rev=f5a416f633d82d293e278e7b1bb4ca135e0b6e16
fwss_rev=305a44723c1f0e612e294f51f5fccfc5a4812a62
evm_rev=98409233b4ed9fb79efa013fe17ad42b155adf03
synapse_rev=2ed75af6c29c1264749b8288bf662ff6e30fed75
synapse_base=82833c2257aec923857107c50a0850e59c2821da

case ${1:-stack} in
  stack) tools=(git flock cargo go cc make forge cast jq python3 docker) ;;
  synapse) tools=(git flock node pnpm docker) ;;
  *) printf 'usage: bash dev/prepare.sh [stack|synapse]\n' >&2; exit 2 ;;
esac
missing=()
for tool in "${tools[@]}"; do command -v "$tool" >/dev/null || missing+=("$tool"); done
if ((${#missing[@]})); then printf 'Missing devnet tools: %s\n' "${missing[*]}" >&2; exit 1; fi
mkdir -p -- "$cache"
cache=$(cd -- "$cache" && pwd)
exec 9>"$cache/prepare-${1:-stack}.lock"
flock 9

# Cache independent, detached checkouts, seeded from local extern objects
# when available. The source build never reads an uncommitted extern file.
pinned_source() {
  local name=$1 revision=$2 remote=$3 destination=${4:-$cache/$1-$2}
  if [[ ! -d "$destination/.git" ]]; then
    if [[ -d "$root/extern/$name/.git" ]]; then
      git clone --quiet --no-checkout "$root/extern/$name" "$destination" >&2
      git -C "$destination" remote set-url origin "$remote"
    else
      git init --quiet "$destination"
      git -C "$destination" remote add origin "$remote"
    fi
  fi
  if ! git -C "$destination" cat-file -e "$revision^{commit}" 2>/dev/null; then
    git -C "$destination" fetch --depth 1 origin "$revision" >&2
  fi
  if git -C "$destination" symbolic-ref --quiet HEAD >/dev/null ||
     [[ $(git -C "$destination" rev-parse --verify HEAD 2>/dev/null || :) != "$revision" ]]; then
    git -C "$destination" checkout --quiet --detach "$revision" >&2
  fi
  printf '%s\n' "$destination"
}

if [[ ${1:-stack} == synapse ]]; then
  # Synapse records a Node 26 runtime and pnpm version in the workspace.
  node -e 'if (+process.versions.node.split(".")[0] < 26) { console.error("Synapse smoke requires Node 26 or later"); process.exit(1) }'
  local_synapse=$root/extern/synapse
  synapse=$cache/synapse-$synapse_rev
  remote=https://github.com/FilOzone/synapse-sdk.git
  if [[ $(git -C "$synapse" rev-parse --verify HEAD 2>/dev/null || :) != "$synapse_rev" ||
        ! -f "$synapse/package.json" ]]; then
    if git -C "$local_synapse" cat-file -e "$synapse_rev^{commit}" 2>/dev/null; then
      pinned_source synapse "$synapse_rev" "$remote" >&2
    else
      pinned_source synapse "$synapse_base" "$remote" "$synapse" >&2
      git -C "$synapse" -c user.name=Kubuxu -c user.email=oss@kubuxu.com -c core.hooksPath=/dev/null \
        am --no-gpg-sign --committer-date-is-author-date "$root/dev/synapse-rhizome.patch" >&2
    fi
  fi
  if [[ $(git -C "$synapse" rev-parse HEAD) != "$synapse_rev" ]]; then
    printf 'Synapse revision mismatch; expected %s in %s\n' "$synapse_rev" "$synapse" >&2
    exit 1
  fi
  if [[ ! -f "$synapse/.rhizome-built" ]]; then
    (cd "$synapse" && pnpm --filter synapse --filter '@filoz/synapse-sdk...' install --frozen-lockfile &&
      TURBO_TELEMETRY_DISABLED=1 pnpm exec turbo run build --filter=@filoz/synapse-sdk) >&2
    touch "$synapse/.rhizome-built"
  fi
  printf '%s\n' "$synapse"
  exit
fi

docker compose version >&2
docker info --format '{{.ServerVersion}}' >&2
anvil=$(pinned_source fvm-anvil "$anvil_rev" https://github.com/Kubuxu/fvm-anvil.git)
curio=$(pinned_source curio "$curio_rev" https://github.com/filecoin-project/curio.git)
fwss=$(pinned_source filecoin-services "$fwss_rev" https://github.com/FilOzone/filecoin-services.git)
recipe=$anvil/tests/curio
skiff_build=$cache/skiff-$curio_rev-$anvil_rev
anvil_bin=$anvil/target/release/fvm-anvil
if [[ ! -x "$anvil_bin" ]]; then
  (cd "$anvil" && cargo build --locked --release -p fvm-anvil --target-dir "$anvil/target") >&2
fi
if [[ ! -x "$skiff_build/bin/skiff" ]]; then
  ffi=$root/extern/curio/extern/filecoin-ffi
  reference=()
  if git -C "$ffi" rev-parse --show-prefix 2>/dev/null | grep -qx ''; then
    reference=(--reference "$ffi")
  fi
  git -C "$curio" submodule update --init --recursive "${reference[@]}" -- extern/filecoin-ffi >&2
  # Recipe fails on a partial build directory; use a private temporary work path.
  work=$(mktemp -d "$cache/skiff-build.XXXXXXXX")
  trap 'rm -rf -- "$work"' EXIT
  GOENV=$work/go-env CURIO_SOURCE=$curio CURIO_BUILD_DIR=$work/tree bash "$recipe/build.sh" >&2
  mv -- "$work/tree" "$skiff_build"
fi
git -C "$fwss" submodule update --init --recursive >&2

assembler_bin=$(command -v evm || :)
if [[ -z "$assembler_bin" || $("$assembler_bin" --version) != *"-g${evm_rev:0:7}" ]]; then
  for tool in autoreconf libtoolize; do command -v "$tool" >/dev/null || { echo "Missing assembler build tool: $tool" >&2; exit 1; }; done
  assembler=$(pinned_source evm "$evm_rev" https://github.com/wjmelements/evm.git)
  if [[ ! -x "$assembler/bin/evm" ]]; then
    git -C "$assembler" submodule update --init --recursive >&2
    make -C "$assembler" bin/evm >&2
  fi
  assembler_bin=$assembler/bin/evm
fi

# Machine-readable paths for start.py; all build logs go to stderr.
printf '%s\n' "$recipe" "$anvil_bin" "$skiff_build/bin/skiff" "$fwss/service_contracts" "$assembler_bin"
