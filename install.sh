#!/bin/sh
# Install the latest signed frmnt release as a self-managed installation.
# Supported platform: Apple Silicon macOS (arm64).
set -eu

repo="Amanse/frmnt"
github="https://github.com/$repo"

fail() {
	printf 'frmnt installer: %s\n' "$*" >&2
	exit 1
}

[ "$(uname -s)" = "Darwin" ] || fail "frmnt requires macOS"
[ "$(uname -m)" = "arm64" ] || fail "frmnt requires Apple Silicon (arm64)"

command -v curl >/dev/null 2>&1 || fail "curl is required"
command -v tar >/dev/null 2>&1 || fail "tar is required"
if command -v shasum >/dev/null 2>&1; then
	sha256_check() { shasum -a 256 -c "$1"; }
elif command -v sha256sum >/dev/null 2>&1; then
	sha256_check() { sha256sum -c "$1"; }
else
	fail "shasum or sha256sum is required"
fi

tag="${FRMNT_VERSION:-}"
if [ -z "$tag" ]; then
	tag=$(curl -fsSLI -o /dev/null -w '%{url_effective}' "$github/releases/latest" | sed 's|.*/tag/||')
fi
case "$tag" in
	v*) version="${tag#v}" ;;
	*) version="$tag"; tag="v$version" ;;
esac
[ -n "$version" ] || fail "could not determine the latest frmnt release"
case "$version" in
	*[!0-9A-Za-z.+-]*) fail "invalid release version: $version" ;;
esac

asset="frmnt_${version}_darwin_arm64.tar.gz"
download="$github/releases/download/$tag"

workdir=$(mktemp -d "${TMPDIR:-/tmp}/frmnt-install.XXXXXX")
trap 'rm -rf "$workdir"' EXIT HUP INT TERM

printf 'Downloading frmnt %s...\n' "$tag" >&2
for file in "$asset" release-manifest.json release-manifest.sig SHA256SUMS; do
	curl -fsSL --retry 3 --retry-delay 1 -o "$workdir/$file" "$download/$file" \
		|| fail "failed to download $file"
done

(cd "$workdir" && sha256_check SHA256SUMS >&2) || fail "release checksum verification failed"
tar -xzf "$workdir/$asset" -C "$workdir" || fail "failed to extract release archive"
[ -x "$workdir/frmnt" ] || fail "release archive did not contain an executable frmnt"

printf 'Installing frmnt %s with self-management...\n' "$version" >&2
"$workdir/frmnt" self install --from "$workdir/$asset" --yes >&2 || fail "frmnt self install failed"

# Ask the signed bootstrap binary for the configured release PATH so custom
# paths work, then resolve the managed launcher for a full-path activation line.
env_line=$("$workdir/frmnt" env) || fail "could not determine the frmnt release PATH"
eval "$env_line"
hash -r 2>/dev/null || true
managed=$(command -v frmnt)
[ -n "$managed" ] || fail "installed frmnt was not found in the release PATH"
"$managed" self status >&2 || true

quoted=$(printf '%s' "$managed" | sed "s/'/'\\\\''/g")
printf 'frmnt %s is installed at %s\n' "$version" "$managed" >&2
if [ -t 1 ]; then
	printf 'Activate it in this shell (or add this line to ~/.zshrc):\n' >&2
fi
printf "eval \"\$('%s' env)\"\n" "$quoted"
