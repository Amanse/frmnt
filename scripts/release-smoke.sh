#!/bin/bash
# Exercise the exact signed release bundle and the Homebrew-tap self lifecycle
# using completely isolated manifests, state, and fake Homebrew prefixes.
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
mkdir -p "$work/data" "$work/config" "$work/current" "$work/brew/bin" "$work/brew/Cellar" "$work/brew/Caskroom" "$work/brew/Library/Taps" "$work/malt/bin"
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
[[ $("$bootstrap" version) == "frmnt ${tag#v}" ]]
"$bootstrap" __self-check >/dev/null

if [[ -n $previous ]]; then
  [[ $previous =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]] || { echo 'invalid previous signed tag' >&2; exit 1; }
  mkdir "$work/previous"
  previous_archive="frmnt_${previous#v}_darwin_arm64.tar.gz"
  url="https://github.com/Amanse/frmnt/releases/download/$previous"
  curl --proto '=https' --proto-redir '=https' -fsSL --retry 3 --max-filesize 65536 -o "$work/previous/release-manifest.json" "$url/release-manifest.json"
  curl --proto '=https' --proto-redir '=https' -fsSL --retry 3 --max-filesize 1024 -o "$work/previous/release-manifest.sig" "$url/release-manifest.sig"
  curl --proto '=https' --proto-redir '=https' -fsSL --retry 3 --max-filesize 536870912 -o "$work/previous/$previous_archive" "$url/$previous_archive"
  verify_bundle "$work/previous" "$previous"
fi

# Isolated fake Homebrew fixture mirroring real Homebrew trust, multi-keg,
# upgrade, pin/dependent check, and item-trust revocation semantics.
cat > "$work/brew/bin/brew" <<'BREW'
#!/bin/bash
set -euo pipefail
prefix=$(cd "$(dirname "$0")/.." && pwd -P)
state_dir="$prefix/.smoke-state"
mkdir -p "$state_dir"
cmd=${1:-}
shift || true

write_keg() {
  local v=$1
  mkdir -p "$prefix/Cellar/frmnt/$v/bin"
  cp "$FRMNT_SMOKE_BINARY" "$prefix/Cellar/frmnt/$v/bin/frmnt"
  chmod +x "$prefix/Cellar/frmnt/$v/bin/frmnt"
  ln -sfn "$prefix/Cellar/frmnt/$v/bin/frmnt" "$prefix/bin/frmnt"
  printf '{"installed_on_request":true,"source":{"tap":"amanse/frmnt","versions":{"stable":"%s"}},"runtime_dependencies":[]}\n' "$v" \
    > "$prefix/Cellar/frmnt/$v/INSTALL_RECEIPT.json"
}

installed_versions() {
  if [[ -f "$state_dir/versions" ]]; then
    cat "$state_dir/versions"
  fi
}

case "$cmd" in
  --prefix)
    printf '%s\n' "$prefix"
    ;;
  tap)
    if [[ $# -eq 0 ]]; then
      if [[ -f "$state_dir/tapped" ]]; then
        printf 'amanse/frmnt\n'
      fi
    else
      mkdir -p "$prefix/Library/Taps/amanse/homebrew-frmnt/.git"
      printf '[remote "origin"]\n\turl = https://github.com/amanse/homebrew-frmnt.git\n' \
        > "$prefix/Library/Taps/amanse/homebrew-frmnt/.git/config"
      touch "$state_dir/tapped"
    fi
    ;;
  trust)
    if [[ ${1:-} == --json=v1 ]]; then
      if [[ -f "$state_dir/trusted" ]]; then
        printf '["amanse/frmnt/frmnt"]\n'
      else
        printf '[]\n'
      fi
    else
      touch "$state_dir/trusted"
    fi
    ;;
  list)
    if [[ ${1:-} == --cask ]]; then
      exit 0
    fi
    if [[ -s "$state_dir/versions" ]]; then
      printf 'amanse/frmnt/frmnt\n'
    fi
    ;;
  uses)
    exit 0
    ;;
  info)
    if [[ -s "$state_dir/versions" && -f "$state_dir/trusted" ]]; then
      entries=""
      while IFS= read -r v; do
        [[ -z "$v" ]] && continue
        entry=$(printf '{"version":"%s","installed_on_request":true,"runtime_dependencies":[]}' "$v")
        if [[ -n "$entries" ]]; then
          entries="$entries,$entry"
        else
          entries="$entry"
        fi
      done < "$state_dir/versions"
      printf '{"formulae":[{"name":"frmnt","full_name":"amanse/frmnt/frmnt","tap":"amanse/frmnt","pinned":false,"installed":[%s]}],"casks":[]}\n' "$entries"
    else
      printf '{"formulae":[],"casks":[]}\n'
    fi
    ;;
  install)
    [[ -f "$state_dir/trusted" ]] || { echo 'untrusted formula' >&2; exit 1; }
    v="${FRMNT_SMOKE_INSTALL_VERSION}"
    write_keg "$v"
    printf '%s\n' "$v" > "$state_dir/versions"
    ;;
  update)
    printf 'Already up-to-date.\n'
    ;;
  upgrade)
    [[ -f "$state_dir/trusted" ]] || { echo 'untrusted formula' >&2; exit 1; }
    v="${FRMNT_SMOKE_UPGRADE_VERSION}"
    write_keg "$v"
    if ! grep -Fxq "$v" "$state_dir/versions" 2>/dev/null; then
      printf '%s\n' "$v" >> "$state_dir/versions"
    fi
    ;;
  uninstall)
    [[ -f "$state_dir/trusted" ]] || { echo 'untrusted formula' >&2; exit 1; }
    force=0
    for arg in "$@"; do
      if [[ "$arg" == --force ]]; then
        force=1
      fi
    done
    # Real Homebrew revokes item trust on uninstall when tap is not trusted.
    rm -f "$state_dir/trusted"
    if [[ $force -eq 1 ]]; then
      rm -rf "$prefix/Cellar/frmnt" "$prefix/bin/frmnt" "$state_dir/versions"
    else
      last=$(tail -n 1 "$state_dir/versions")
      rm -rf "$prefix/Cellar/frmnt/$last" "$prefix/bin/frmnt"
      grep -Fxv "$last" "$state_dir/versions" > "$state_dir/versions.tmp" || true
      mv "$state_dir/versions.tmp" "$state_dir/versions"
    fi
    ;;
  *)
    echo "unexpected fake brew command: $cmd $*" >&2
    exit 1
    ;;
esac
BREW
chmod +x "$work/brew/bin/brew"
export FRMNT_SMOKE_BINARY="$bootstrap"
export FRMNT_SMOKE_INSTALL_VERSION="${tag#v}"
export FRMNT_SMOKE_UPGRADE_VERSION="${tag#v}.1"

"$bootstrap" --config "$config" self status --json >/dev/null
"$bootstrap" --config "$config" self install --dry-run >/dev/null
"$bootstrap" --config "$config" self install --yes
grep -Fq "tap 'amanse/frmnt'" "$work/data/Brewfile"
grep -Fq "brew 'amanse/frmnt/frmnt', trusted: true" "$work/data/Brewfile"
"$work/brew/bin/frmnt" --config "$config" self status
"$bootstrap" --config "$config" self upgrade --dry-run >/dev/null
upgrade_json=$("$bootstrap" --config "$config" self upgrade --yes --json)
grep -Fq "\"upgraded\": true" <<<"$upgrade_json"
"$bootstrap" --config "$config" self uninstall --yes
if grep -Fq "amanse/frmnt/frmnt" "$work/data/Brewfile"; then
  echo 'Brewfile declaration remained after self uninstall' >&2
  exit 1
fi
[[ ! -d "$work/brew/Cellar/frmnt" ]]
"$bootstrap" --config "$config" self purge --dry-run >/dev/null
"$bootstrap" --config "$config" self purge --yes >/dev/null
echo 'isolated signed tap self lifecycle smoke passed'
