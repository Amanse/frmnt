#!/bin/bash
# Exercise the exact signed bundle with isolated manifests and native prefixes.
set -euo pipefail
if [[ $# != 2 && $# != 3 ]]; then
  echo 'usage: release-smoke.sh BUNDLE_DIRECTORY TAG [PREVIOUS_SIGNED_TAG]' >&2
  exit 1
fi
bundle=$(cd "$1" && pwd -P)
tag=$2
previous=${3:-}
source=$(cd "$(dirname "$0")/.." && pwd -P)
work=$(mktemp -d "${TMPDIR:-/tmp}/frmnt-release-smoke.XXXXXX")
work=$(cd "$work" && pwd -P)
trap 'rm -rf "$work"' EXIT
export TERM=dumb NO_COLOR=1
export XDG_CONFIG_HOME="$work/xdg-config" XDG_DATA_HOME="$work/xdg-data" XDG_STATE_HOME="$work/xdg-state"
export MALT_PREFIX="$work/malt"
mkdir -p "$work/data" "$work/config" "$work/current" "$work/brew/bin" "$work/malt/bin"
config="$work/config/config.yml"
touch "$work/data/Brewfile"
cat > "$config" <<EOF
backend: brew
project_store: frmnt
brew:
  prefix: $work/brew
  executable: $work/brew/bin/brew
malt:
  prefix: $work/malt
  executable: $work/malt/bin/malt
paths:
  data: $work/data
  brewfile: $work/data/Brewfile
  store: $work/data/store
  releases: $work/data/releases
  state: $work/state
  config: $config
EOF
verify_bundle() {
  FRMNT_VERSION="$2" /bin/sh "$source/install.sh" --verify-only "$1"
}
verify_bundle "$bundle" "$tag"
archive="$bundle/frmnt_${tag#v}_darwin_arm64.tar.gz"
tar -xzf "$archive" -C "$work/current"
bootstrap="$work/current/frmnt"
managed="$work/data/releases/global/bin/frmnt"

if [[ -n $previous ]]; then
  [[ $previous =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]] || { echo 'invalid previous signed tag' >&2; exit 1; }
  mkdir "$work/previous" "$work/previous-bin"
  previous_archive="frmnt_${previous#v}_darwin_arm64.tar.gz"
  url="https://github.com/Amanse/frmnt/releases/download/$previous"
  curl --proto '=https' --proto-redir '=https' -fsSL --retry 3 --max-filesize 65536 -o "$work/previous/release-manifest.json" "$url/release-manifest.json"
  curl --proto '=https' --proto-redir '=https' -fsSL --retry 3 --max-filesize 1024 -o "$work/previous/release-manifest.sig" "$url/release-manifest.sig"
  curl --proto '=https' --proto-redir '=https' -fsSL --retry 3 --max-filesize 536870912 -o "$work/previous/$previous_archive" "$url/$previous_archive"
  verify_bundle "$work/previous" "$previous"
  tar -xzf "$work/previous/$previous_archive" -C "$work/previous-bin"
  "$work/previous-bin/frmnt" --config "$config" self install --from "$work/previous/$previous_archive" --yes
  [[ $("$managed" --config "$config" version) == "frmnt ${previous#v}" ]]
  "$managed" --config "$config" self upgrade --from "$archive" --yes
  [[ $("$managed" --config "$config" version) == "frmnt ${tag#v}" ]]
  "$managed" --config "$config" self rollback --yes
  [[ $("$managed" --config "$config" version) == "frmnt ${previous#v}" ]]
  "$managed" --config "$config" self upgrade --latest --from "$archive" --yes
else
  "$bootstrap" --config "$config" self install --from "$archive" --yes
fi
[[ $("$managed" --config "$config" version) == "frmnt ${tag#v}" ]]
"$managed" --config "$config" self status
"$managed" --config "$config" self uninstall --yes
[[ ! -e $managed && ! -L $managed ]]
"$bootstrap" --config "$config" self purge --yes
"$bootstrap" --config "$config" self purge --yes
if [[ -n $previous ]]; then
  if "$bootstrap" --config "$config" self install --from "$work/previous/$previous_archive" --yes > "$work/replay.log" 2>&1; then
    echo 'older release was accepted after purge' >&2
    exit 1
  fi
  grep -F 'older signed release sequence' "$work/replay.log"
fi
"$bootstrap" --config "$config" self install --from "$archive" --yes
[[ $("$managed" --config "$config" version) == "frmnt ${tag#v}" ]]
echo 'isolated signed lifecycle smoke passed'
