# Producing a self-manageable frmnt release

The development binary intentionally has no official signing key embedded. `self install`, upgrade and rollback require signed official release metadata. The existing v0.1.1 release is unsigned and cannot become an automatic self-upgrade target. No production private key is stored in the repository.

## Create and retain the trust anchor

Generate the signing seed once, in a private location outside the repository. Keep the returned public key for builds and protect the private seed separately.

```sh
go run ./cmd/frmnt-release-sign keygen --key /absolute/private/path/frmnt-release-seed
```

Build the release binary with that public key and the exact tag version. `FRMNT_RELEASE_PUBLIC_KEY` here is the 64-character hexadecimal public key printed by keygen.

```sh
MACOSX_DEPLOYMENT_TARGET=14.0 CGO_ENABLED=1 GOOS=darwin GOARCH=arm64 \
  go build -mod=readonly -trimpath \
  -ldflags "-s -w -X frmnt/internal/cli.Version=0.2.0 -X frmnt/internal/githubrelease.OfficialPublicKeyHex=$FRMNT_RELEASE_PUBLIC_KEY" \
  -o staging/frmnt ./cmd/frmnt
```

Create `frmnt_0.2.0_darwin_arm64.tar.gz` containing the executable at member path `frmnt`. The binary also implements the stable launcher protocol, so a separate launcher binary is unnecessary. Check `./staging/frmnt version` and `./staging/frmnt __self-check`.

## Sign the exact uploaded asset

Create a draft GitHub release for the version tag and upload the archive. Obtain the numeric repository, draft release and uploaded asset IDs using the authenticated GitHub REST API. Sign the uploaded artifact before publishing the release. The IDs bind the proof to the exact release and asset, including private repositories.

```sh
go run ./cmd/frmnt-release-sign sign \
  --key /absolute/private/path/frmnt-release-seed \
  --archive staging/frmnt_0.2.0_darwin_arm64.tar.gz \
  --repo-id "$FRMNT_REPO_ID" --release-id "$FRMNT_RELEASE_ID" \
  --asset-id "$FRMNT_ASSET_ID" --tag v0.2.0 --sequence 1 \
  --min-os 14.0 --output staging
```

Upload `release-manifest.json` and `release-manifest.sig` from `staging`, alongside the archive and SHA-256 checksum file. The proof is Ed25519 over canonical JSON and the sequence must strictly increase for each newly published self version. A normal self upgrade rejects replay of older signed releases. Explicit rollback selects a previously activated version and pins that release in the companion file.

Run fixture tests and a disposable macOS smoke test with the exact public key before publication. Test the current launcher against the next version; the launcher protocol and state compatibility fields must match the actual executable. Key rotation across stable launchers requires a separately reviewed trust transition.

## Bootstrap

After downloading the signed release and its proof files, extract the archive and invoke the new binary directly. Keep the archive and proof files together for offline install.

```sh
./frmnt self install --from /absolute/path/frmnt_0.2.0_darwin_arm64.tar.gz --yes
./frmnt env
```

For a private GitHub repository, use `--github-auth gh` with an authenticated GitHub CLI, or `--github-auth env` with an explicitly supplied `GH_TOKEN`. After opting into the printed PATH, run `frmnt self status` to verify the active managed executable. `frmnt self upgrade` and `frmnt self rollback` use the signed release policy. Ordinary garbage collection protects all verified self recovery versions. `frmnt self uninstall --yes` deliberately deactivates the manager while leaving verified recovery data and user declarations/history that are unrelated to the self package. It requires `--keep-packages` if other release packages are active. Complete deletion of recovery/state data remains an external recovery operation; automated full purge is outside the current implementation.

An independently verified bootstrap remains usable when the active manager or GitHub credentials are unavailable. The optional Homebrew distribution remains independent of the GitHub release store.
