#!/bin/sh
# Install the latest signed frmnt release as a self-managed installation.
# Supported platform: Apple Silicon macOS (arm64).
set -eu

repo="Amanse/frmnt"
github="https://github.com/$repo"
# This trust anchor is deliberately embedded in the installer. Never obtain
# the verification key from the release being downloaded.
public_key="31ce7dab0080cba9dc8d26ffc98ea8f5db506936a9e12fcecc3ec585709142f0"

fail() {
	printf 'frmnt installer: %s\n' "$*" >&2
	exit 1
}

[ "$(uname -s)" = "Darwin" ] || fail "frmnt requires macOS"
[ "$(uname -m)" = "arm64" ] || fail "frmnt requires Apple Silicon (arm64)"

command -v shasum >/dev/null 2>&1 || fail "shasum is required"
[ -x /usr/bin/plutil ] || fail "macOS plutil is required"
[ -x /usr/bin/xxd ] || fail "macOS xxd is required"

workdir=$(mktemp -d "${TMPDIR:-/tmp}/frmnt-install.XXXXXX")
trap 'rm -rf "$workdir"' EXIT
trap 'exit 1' HUP INT TERM

normalize_tag() {
	case "$1" in
		v*) tag=$1 ;;
		*) tag="v$1" ;;
	esac
	version=${tag#v}
	case "$version" in
		''|*[!0-9A-Za-z.+-]*) fail "invalid release version" ;;
	esac
}

manifest_field() {
	/usr/bin/plutil -extract "$1" raw -expect "$2" -o - "$manifest" 2>/dev/null
}

verify_signature() {
	[ "$(stat -f %z "$manifest")" -le 65536 ] || fail "release manifest exceeds size limit"
	[ "$(stat -f %z "$signature")" -le 1024 ] || fail "release signature exceeds size limit"
	sig_hex=$(cat "$signature")
	case "$sig_hex" in
		*[!0-9a-fA-F]*) fail "invalid release signature encoding" ;;
	esac
	[ "${#sig_hex}" -eq 128 ] || fail "invalid release signature length"
	printf '%s' "$sig_hex" | /usr/bin/xxd -r -p > "$workdir/signature.bin"
	printf '302a300506032b6570032100%s' "$public_key" | /usr/bin/xxd -r -p > "$workdir/public.der"

	# macOS ships LibreSSL on some supported versions. OpenSSL 3+ supports
	# raw Ed25519 verification; Apple CryptoKit is a fallback on Macs with
	# Command Line Tools or Xcode already available.
	openssl=$(command -v openssl || true)
	if [ -n "$openssl" ]; then
		openssl_version=$("$openssl" version 2>/dev/null || true)
		case "$openssl_version" in
			OpenSSL\ [3-9].*|OpenSSL\ [1-9][0-9].*)
				"$openssl" pkeyutl -verify -pubin -keyform DER -inkey "$workdir/public.der" \
					-rawin -in "$manifest" -sigfile "$workdir/signature.bin" >&2 \
					|| fail "release manifest signature verification failed"
				return ;;
		esac
	fi
	if /usr/bin/xcode-select -p >/dev/null 2>&1; then
		cat > "$workdir/verify.swift" <<'SWIFT'
import CryptoKit
import Foundation

let args = CommandLine.arguments
let key = try Data(contentsOf: URL(fileURLWithPath: args[1]))
let signature = try Data(contentsOf: URL(fileURLWithPath: args[2]))
let message = try Data(contentsOf: URL(fileURLWithPath: args[3]))
let publicKey = try Curve25519.Signing.PublicKey(rawRepresentation: key)
guard publicKey.isValidSignature(signature, for: message) else { exit(1) }
SWIFT
		printf '%s' "$public_key" | /usr/bin/xxd -r -p > "$workdir/public.bin"
		/usr/bin/xcrun swift -module-cache-path "$workdir/swift-cache" "$workdir/verify.swift" \
			"$workdir/public.bin" "$workdir/signature.bin" "$manifest" >&2 \
			|| fail "release manifest signature verification failed (CryptoKit)"
		return
	fi
	fail "a trusted Ed25519 verifier is required (OpenSSL 3+ or Apple Command Line Tools)"
}

# Verify the manifest before trusting any metadata or extracting the archive.
# Expected tag is supplied for network downloads and optional for local bundles.
verify_manifest() {
	manifest="$1/release-manifest.json"
	signature="$1/release-manifest.sig"
	verify_signature
	[ "$(manifest_field schema integer)" = "1" ] || fail "unsupported signed manifest schema"
	[ "$(manifest_field repo string)" = "amanse/frmnt" ] || fail "wrong signed repository"
	[ "$(manifest_field repository_id integer)" = "1503625443" ] || fail "wrong signed repository ID"
	[ "$(manifest_field platform string)" = "darwin/arm64" ] || fail "wrong signed platform"
	signed_tag=$(manifest_field tag string) || fail "missing signed tag"
	if [ -n "$tag" ]; then
		[ "$signed_tag" = "$tag" ] || fail "signed release tag mismatch"
	fi
	normalize_tag "$signed_tag"
	[ "$signed_tag" = "$tag" ] || fail "invalid signed tag"
	asset="frmnt_${version}_darwin_arm64.tar.gz"
	[ "$(manifest_field asset string)" = "$asset" ] || fail "signed asset name mismatch"
	signed_size=$(manifest_field size integer) || fail "missing signed archive size"
	case "$signed_size" in
		''|*[!0-9]*) fail "invalid signed archive size" ;;
	esac
	[ "$signed_size" -gt 0 ] && [ "$signed_size" -le 536870912 ] || fail "signed archive size out of range"
	signed_sha=$(manifest_field sha256 string) || fail "missing signed SHA-256"
	case "$signed_sha" in
		*[!0-9a-f]*) fail "invalid signed SHA-256" ;;
	esac
	[ "${#signed_sha}" -eq 64 ] || fail "invalid signed SHA-256 length"
}

verify_archive() {
	archive="$1/$asset"
	[ -f "$archive" ] && [ ! -L "$archive" ] || fail "release archive is missing or linked"
	[ "$(stat -f %z "$archive")" = "$signed_size" ] || fail "signed archive size mismatch"
	actual_sha=$(shasum -a 256 < "$archive") || fail "could not hash release archive"
	[ "${actual_sha%% *}" = "$signed_sha" ] || fail "signed archive SHA-256 mismatch"
	printf 'Verified signed release %s (%s)\n' "$tag" "$signed_sha" >&2
}

tag=""
if [ -n "${FRMNT_VERSION:-}" ]; then
	normalize_tag "$FRMNT_VERSION"
fi

if [ "${1:-}" = "--verify-only" ]; then
	[ "$#" -eq 2 ] || fail "usage: install.sh --verify-only DIRECTORY"
	[ -d "$2" ] || fail "release bundle directory is missing"
	bundle=$(cd "$2" && pwd -P) || fail "could not resolve release bundle"
	# Read the signed metadata from private copies so parsing cannot observe
	# different bytes than signature verification.
	for file in release-manifest.json release-manifest.sig; do
		[ -f "$bundle/$file" ] && [ ! -L "$bundle/$file" ] || fail "release proof is missing or linked"
		head -c 65537 "$bundle/$file" > "$workdir/$file" || fail "could not copy release proof"
	done
	verify_manifest "$workdir"
	verify_archive "$bundle"
	exit 0
fi
[ "$#" -eq 0 ] || fail "usage: install.sh [--verify-only DIRECTORY]"
command -v curl >/dev/null 2>&1 || fail "curl is required"
command -v tar >/dev/null 2>&1 || fail "tar is required"
if [ -z "$tag" ]; then
	latest=$(curl --proto '=https' --proto-redir '=https' -fsSLI -o /dev/null -w '%{url_effective}' "$github/releases/latest") \
		|| fail "could not determine the latest frmnt release"
	case "$latest" in
		"$github/releases/tag/"*) normalize_tag "${latest##*/}" ;;
		*) fail "invalid latest release URL" ;;
	esac
fi

download="$github/releases/download/$tag"
printf 'Downloading frmnt %s...\n' "$tag" >&2
for file in release-manifest.json release-manifest.sig; do
	curl --proto '=https' --proto-redir '=https' -fsSL --retry 3 --retry-delay 1 --max-filesize 65536 \
		-o "$workdir/$file" "$download/$file" || fail "failed to download $file"
done
verify_manifest "$workdir"
curl --proto '=https' --proto-redir '=https' -fsSL --retry 3 --retry-delay 1 --max-filesize "$signed_size" \
	-o "$workdir/$asset" "$download/$asset" || fail "failed to download $asset"
verify_archive "$workdir"

# Extraction and execution are permitted only after independent signature,
# expected release identity and exact archive digest verification.
tar -xzf "$workdir/$asset" -C "$workdir" || fail "failed to extract release archive"
[ -x "$workdir/frmnt" ] || fail "release archive did not contain an executable frmnt"

set --
if [ -n "${FRMNT_CONFIG:-}" ]; then
	case "$FRMNT_CONFIG" in
		/*) set -- --config "$FRMNT_CONFIG" ;;
		*) fail "FRMNT_CONFIG must be an absolute path" ;;
	esac
fi
printf 'Installing frmnt %s via the official Homebrew tap...\n' "$version" >&2
"$workdir/frmnt" "$@" self install --yes >&2 || fail "frmnt self install failed"

check_installed_tap() {
	status_json="$workdir/self-status.json"
	"$workdir/frmnt" "$@" self status --json > "$status_json" || fail "frmnt self status failed"
	installed_prefix=$(/usr/bin/plutil -extract prefix raw -expect string -o - "$status_json" 2>/dev/null) \
		|| fail "could not determine Homebrew prefix from self status"
	tap_official=$(/usr/bin/plutil -extract tap_official raw -expect bool -o - "$status_json" 2>/dev/null || true)
	formula_trusted=$(/usr/bin/plutil -extract formula_trusted raw -expect bool -o - "$status_json" 2>/dev/null || true)
	prefix_bin_owned=$(/usr/bin/plutil -extract prefix_bin_owned raw -expect bool -o - "$status_json" 2>/dev/null || true)
	installed_bin="$installed_prefix/bin/frmnt"
	# Verify ownership through the cryptographically verified bootstrap BEFORE
	# executing <prefix>/bin/frmnt so a foreign binary at that path is never run.
	if [ "$tap_official" != "true" ] || [ "$formula_trusted" != "true" ]; then
		fail "official item-trusted Homebrew tap formula Amanse/frmnt/frmnt was not verified"
	fi
	if [ "$prefix_bin_owned" != "true" ]; then
		if [ -e "$installed_bin" ] || [ -L "$installed_bin" ]; then
			fail "$installed_bin is not owned by the official Homebrew tap formula Amanse/frmnt/frmnt"
		fi
		observed_version=""
		return 1
	fi
	[ -x "$installed_bin" ] || { observed_version=""; return 1; }
	observed_version=$("$installed_bin" version 2>/dev/null || true)
	[ "$observed_version" = "frmnt $version" ]
}

observed_version=""
if ! check_installed_tap "$@"; then
	printf 'Updating Homebrew tap to install frmnt %s...\n' "$version" >&2
	"$workdir/frmnt" "$@" self upgrade --yes >&2 || fail "frmnt self upgrade failed"
	if ! check_installed_tap "$@"; then
		fail "Homebrew tap Amanse/frmnt/frmnt installed '${observed_version:-unknown}' instead of requested 'frmnt $version'"
	fi
fi
"$workdir/frmnt" "$@" self status >&2 || fail "frmnt self status failed"
printf 'frmnt %s is installed via Homebrew tap Amanse/frmnt/frmnt\n' "$version" >&2
