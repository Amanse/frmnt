# Producing a self-manageable frmnt release

The official Ed25519 public trust anchor is embedded in the source beginning with v0.2.0. `self install`, upgrade and rollback require signed official release metadata. v0.1.1 predates self-management. The production private key is stored outside the repository.

## Create and retain the trust anchor

The signing seed has already been generated. Keep it in a private location outside the repository, with a secure backup. Derive its public key and compare it against the embedded trust anchor before building a release.

```sh
go run ./cmd/frmnt-release-sign public-key --key /absolute/private/path/frmnt-release-seed
```

Set the source version to match the release tag. Build from a clean commit using the embedded public trust anchor.

```sh
MACOSX_DEPLOYMENT_TARGET=14.0 CGO_ENABLED=1 GOOS=darwin GOARCH=arm64 \
  go build -mod=readonly -trimpath \
  -ldflags "-s -w" \
  -o staging/frmnt ./cmd/frmnt
```

Create `frmnt_0.2.2_darwin_arm64.tar.gz` containing the executable at member path `frmnt`. The binary also implements the stable launcher protocol, so a separate launcher binary is unnecessary. Check `./staging/frmnt version` and `./staging/frmnt __self-check`.

## Sign the exact uploaded asset

Create a draft GitHub release for the version tag and upload the archive. Obtain the numeric repository, draft release and uploaded asset IDs using the authenticated GitHub REST API. Sign the uploaded artifact before publishing the release. The IDs bind the proof to the exact release and asset, including private repositories.

```sh
go run ./cmd/frmnt-release-sign sign \
  --key /absolute/private/path/frmnt-release-seed \
  --archive staging/frmnt_0.2.2_darwin_arm64.tar.gz \
  --repo-id "$FRMNT_REPO_ID" --release-id "$FRMNT_RELEASE_ID" \
  --asset-id "$FRMNT_ASSET_ID" --tag v0.2.2 --sequence 3 \
  --min-os 14.0 --output staging
```

Upload `release-manifest.json` and `release-manifest.sig` from `staging`, alongside the archive and SHA-256 checksum file. The proof is Ed25519 over canonical JSON and the sequence must strictly increase for each newly published self version. A normal self upgrade rejects replay of older signed releases. Explicit rollback selects a previously activated version and pins that release in the companion file.

Run fixture tests and a disposable macOS smoke test with the exact public key before publication. Test the current launcher against the next version; the launcher protocol and state compatibility fields must match the actual executable. Key rotation across stable launchers requires a separately reviewed trust transition.

## Bootstrap

After downloading the release and its proof files, use a trusted copy of `install.sh` to independently verify the signature and exact archive digest before extraction. Keep the archive and proof files together for offline install. The installer needs OpenSSL 3 or newer, or Apple CryptoKit through existing Command Line Tools/Xcode.

```sh
FRMNT_VERSION=v0.2.2 sh ./install.sh --verify-only "$PWD"
tar -xzf frmnt_0.2.2_darwin_arm64.tar.gz
./frmnt self install --from "$PWD/frmnt_0.2.2_darwin_arm64.tar.gz" --yes
./frmnt env
```

For a private GitHub repository, use `--github-auth gh` with an authenticated GitHub CLI, or `--github-auth env` with an explicitly supplied `GH_TOKEN`. After opting into the printed PATH, run `frmnt self status` to verify the active managed executable. `frmnt self upgrade` and `frmnt self rollback` use the signed release policy. Ordinary garbage collection protects all verified self recovery versions. `frmnt self uninstall --yes` deliberately deactivates the manager while leaving verified recovery data and user declarations/history that are unrelated to the self package. It requires `--keep-packages` if other release packages are active. After uninstall, an independently verified external bootstrap can run `./frmnt self purge --dry-run` followed by `./frmnt self purge --yes`. This removes verified inactive self payloads and unreferenced self archives while retaining replay protection and unrelated state. `frmnt gc --github --cache` separately collects unreferenced verified archive blobs.

An independently verified bootstrap remains usable when the active manager or GitHub credentials are unavailable. The optional Homebrew distribution remains independent of the GitHub release store.
