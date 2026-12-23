#!/bin/bash
# Build from an existing stable tag. No signing, upload or repository changes.
set -euo pipefail

if [[ $# != 2 ]]; then
  echo 'usage: release-build.sh TAG OUTPUT_DIRECTORY' >&2
  exit 1
fi
tag=$1
output=$2
[[ $tag =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]] || { echo 'invalid stable release tag' >&2; exit 1; }
[[ $(uname -s) == Darwin && $(uname -m) == arm64 ]] || { echo 'release build requires Apple Silicon macOS' >&2; exit 1; }
commit=$(git rev-parse HEAD)
[[ $(git rev-parse "refs/tags/$tag^{commit}") == "$commit" ]] || { echo 'tag does not point to checked-out commit' >&2; exit 1; }
[[ -z $(git status --porcelain) ]] || { echo 'release requires a clean checkout' >&2; exit 1; }
# The exact compiler version lives in go.mod, with no automatic toolchain fallback.
export GOTOOLCHAIN=local
required_go=$(awk '$1 == "go" {print $2}' go.mod)
[[ $(go env GOVERSION) == "go$required_go" ]] || { echo 'incorrect Go toolchain' >&2; exit 1; }
export CGO_ENABLED=1 GOOS=darwin GOARCH=arm64 MACOSX_DEPLOYMENT_TARGET=14.0
export CGO_CFLAGS=-mmacosx-version-min=14.0 CGO_LDFLAGS=-mmacosx-version-min=14.0

mkdir -p "$output"
output=$(cd "$output" && pwd -P)
source=$(git rev-parse --show-toplevel)
source=$(cd "$source" && pwd -P)
case "$output/" in "$source/"*) echo 'release output must be outside source checkout' >&2; exit 1 ;; esac
work=$(mktemp -d "${TMPDIR:-/tmp}/frmnt-release-build.XXXXXX")
trap 'rm -rf "$work"' EXIT
binary="$work/frmnt"
go build -mod=readonly -trimpath -buildvcs=true -ldflags='-s -w' -o "$binary" ./cmd/frmnt
export TERM=dumb NO_COLOR=1
[[ $("$binary" version) == "frmnt ${tag#v}" ]] || { echo 'release tag/version mismatch' >&2; exit 1; }
[[ $(lipo -archs "$binary") == arm64 ]] || { echo 'unexpected Mach-O architecture' >&2; exit 1; }
minos=$(otool -l "$binary" | awk '/LC_BUILD_VERSION/{load=1} load && /minos/{print $2; load=0}')
[[ $minos == 14.0 ]] || { echo 'unexpected deployment target' >&2; exit 1; }
codesign --verify "$binary"
metadata=$(go version -m "$binary")
grep -Fq "vcs.revision=$commit" <<< "$metadata"
grep -Fq 'vcs.modified=false' <<< "$metadata"
"$binary" __self-check
"$binary" help >/dev/null
python3 scripts/release.py archive --binary "$binary" --license LICENSE --output "$output/frmnt_${tag#v}_darwin_arm64.tar.gz"
