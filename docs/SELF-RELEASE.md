# Producing a self-manageable frmnt release

The official Ed25519 public trust anchor is embedded in the source beginning with v0.2.0. `self install`, upgrade and rollback require signed official release metadata. v0.1.1 predates self-management. The production private key is stored outside the repository.

## Automated release workflow

The `CI` workflow tests pull requests, main and release tags on a GitHub-hosted Apple Silicon macOS runner. It checks the exact Go version from `go.mod`, formatting, race-enabled tests, vet and offline release fixtures. On tags it also checks that the actual executable version and source commit match the tag and that the arm64 Mach-O has deployment target macOS 14.0. Equivalent binaries and license text produce deterministic archive bytes. The hosted SDK can change between builds.

The `Signed release` workflow is a manual dispatch from `main`. It requires a stable `vMAJOR.MINOR.PATCH` tag pointing to the dispatched commit and a new monotonically increasing sequence. This keeps an ordinary branch push or pull request from publishing a release. The build job uses read-only repository permissions. A separate publication job uses the `signed-release` environment, obtains the verified build artifact by its workflow artifact ID and builds its signing/verifying tool from the same trusted commit. Only the signing step receives the signing seed. It creates a private temporary key file, removes the secret from the child environment before calling the signer, and removes the file when the step exits. Signing, smoke testing and uploading are separate steps. No signing seed is included in a build artifact or release asset.

### One-time GitHub setup

Before dispatching a real release, configure the official repository's **Settings → Environments → signed-release** environment. Restrict deployment branches to `main`, require a trusted reviewer if another maintainer is available, and keep tag creation and changes to release workflow files under maintainer control. GitHub-hosted runners and the pinned actions are part of the trusted build and signing chain.

Choose whether to authorize GitHub Actions to hold a copy of the existing signing seed. If authorized, store the contents of the existing local seed file as the environment secret `FRMNT_RELEASE_SIGNING_SEED`, using GitHub's environment secret UI or the CLI with redirected stdin. Preserve the current key and public trust anchor, and maintain an offline backup. The command below assumes the maintainer has explicitly approved transferring the key to GitHub.

```sh
gh secret set FRMNT_RELEASE_SIGNING_SEED --env signed-release --repo Amanse/frmnt \
  < /absolute/private/path/frmnt-release-seed
```

The environment should contain only the signing secret. A separate environment and appropriately scoped repository credential configure the optional Homebrew updater. The CI and release workflows use the repository's automatically provided `GITHUB_TOKEN` with job-level permissions.

### Publish a new version

1. Update `internal/cli/cli.go` so `frmnt version` reports the intended release version. Review and commit the source and workflows on main.
2. Create and push the intended annotated version tag at that exact main commit. The workflow uses an existing tag and fails if its reference changes, including an annotated tag resolving to a different commit.
3. Select a signed sequence greater than every signed historical release and draft. The next sequence after v0.2.5 is 7, provided no later sequence has been signed. Dispatch the release workflow from main with these inputs. For example, after preparing v0.2.6:

   ```sh
   gh workflow run release.yml --repo Amanse/frmnt --ref main \
     -f tag=v0.2.6 -f sequence=7
   ```

4. Review the run and any environment approval. The pipeline creates or recovers a draft, confirms the actual repository/release/archive IDs and remote archive digest, and verifies signed historical manifests before signing. It independently verifies the signed bundle using `install.sh --verify-only` and uses temporary stores to test installation, upgrade from the previous public signed release, rollback, reinstall, purge and replay rejection. Only after all checks pass does it upload proofs, verify all four remote assets and publish the draft as latest.

Keep every previously signed release and draft proof and protect its tag and assets against replacement/deletion. The workflow verifies the signed sequence in every extant release, including complete signed drafts, and rejects any other incomplete signed draft. It also has a committed high-water floor of 3 for the initial v0.2.0–v0.2.2 history. Deleting later signed history can erase evidence of consumed sequences. An unpublished signed sequence is still consumed, and manually publishing must be serialized with automation.

### Recover an interrupted publication

Failed signing, upload or smoke tests leave the release as a draft. Rerun the failed publication job using its original successful build artifact (retained for 14 days). For example, use **Re-run failed jobs** in the Actions UI. Existing uploads must match byte-for-byte, including the archive's digest and its original numeric asset ID. The script reuses only exact matching assets and refuses conflicting uploads. If the build runner image or SDK changes, a rebuilt archive can differ and the pipeline will refuse to replace the existing draft's asset. Recover the original archive rather than deleting or overwriting it. Never delete or replace a signed archive, proof or tag. Reconcile an incomplete earlier signed draft before beginning a different release. Treat conflicting or tampered artifacts as a release incident and inspect the draft before proceeding.

If publication succeeded but the job ended before recording success, rerunning verifies the exact published release, matching sequence, checksums and latest status and exits successfully without publishing again.

### Homebrew hand-off

When Homebrew distribution has been configured, set the repository Actions variable `FRMNT_HOMEBREW_ENABLED` to `true`. The final release job dispatches the separate `homebrew-tap-update.yml` workflow using `workflow_dispatch` and the published tag. The updater then runs under its own environment and credentials. Publication uses the repository `GITHUB_TOKEN`, whose ordinary `release: published` events do not run another Actions workflow automatically. The explicit dispatch is exempt from that restriction and keeps cross-repository credentials out of the release workflow. The updater can also be dispatched directly:

```sh
gh workflow run homebrew-tap-update.yml --repo Amanse/frmnt --ref main -f tag=v0.2.5
```

See the [Homebrew distribution procedure](HOMEBREW-PACKAGING.md) for prerequisite tap configuration and validation. These workflows are prepared locally and require repository settings, secrets and the first successful hosted run before automated distribution is operational.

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

Create the versioned `frmnt_VERSION_darwin_arm64.tar.gz` containing the executable at member path `frmnt` and the MIT `LICENSE` notice. The binary also implements the stable launcher protocol, so a separate launcher binary is unnecessary. Check `./staging/frmnt version` and `./staging/frmnt __self-check`. Given a clean checkout of the tagged version on Apple Silicon macOS, `scripts/release-build.sh TAG /absolute/output-directory` builds and verifies this archive locally without a signing key or network publication.

## Sign the exact uploaded asset

Create a draft GitHub release for the version tag and upload the archive. Obtain the numeric repository, draft release and uploaded asset IDs using the authenticated GitHub REST API. Sign the uploaded artifact before publishing the release. The IDs bind the proof to the exact release and asset, including private repositories.

```sh
go run ./cmd/frmnt-release-sign sign \
  --key /absolute/private/path/frmnt-release-seed \
  --archive staging/frmnt_0.2.5_darwin_arm64.tar.gz \
  --repo-id "$FRMNT_REPO_ID" --release-id "$FRMNT_RELEASE_ID" \
  --asset-id "$FRMNT_ASSET_ID" --tag v0.2.5 --sequence 6 \
  --min-os 14.0 --output staging
```

Upload `release-manifest.json` and `release-manifest.sig` from `staging`, alongside the archive and SHA-256 checksum file. The proof is Ed25519 over canonical JSON and the sequence must strictly increase for each newly signed self version. A normal self upgrade rejects replay of older signed releases. Explicit rollback selects a previously activated version and pins that release in the companion file. The signer also provides a public-key-only verifier for release tooling:

```sh
go run ./cmd/frmnt-release-sign verify \
  --manifest staging/release-manifest.json \
  --signature staging/release-manifest.sig
```

The verifier emits canonical signed metadata only after validating the embedded public key. Check the actual uploaded asset ID, size and SHA-256 separately against that metadata.

Run fixture tests and a disposable macOS smoke test with the exact public key before publication. Test the current launcher against the next version; the launcher protocol and state compatibility fields must match the actual executable. Key rotation across stable launchers requires a separately reviewed trust transition.

## Bootstrap

After downloading the release and its proof files, use a trusted copy of `install.sh` to independently verify the signature and exact archive digest before extraction. Keep the archive and proof files together for offline install. The installer needs OpenSSL 3 or newer, or Apple CryptoKit through existing Command Line Tools/Xcode.

```sh
FRMNT_VERSION=v0.2.5 sh ./install.sh --verify-only "$PWD"
tar -xzf frmnt_0.2.5_darwin_arm64.tar.gz
./frmnt self install --from "$PWD/frmnt_0.2.5_darwin_arm64.tar.gz" --yes
./frmnt env
```

For a private GitHub repository, use `--github-auth gh` with an authenticated GitHub CLI, or `--github-auth env` with an explicitly supplied `GH_TOKEN`. After opting into the printed PATH, run `frmnt self status` to verify the active managed executable. `frmnt self upgrade` and `frmnt self rollback` use the signed release policy. Ordinary garbage collection protects all verified self recovery versions. `frmnt self uninstall --yes` deliberately deactivates the manager while leaving verified recovery data and user declarations/history that are unrelated to the self package. It requires `--keep-packages` if other release packages are active. After uninstall, an independently verified external bootstrap can run `./frmnt self purge --dry-run` followed by `./frmnt self purge --yes`. This removes verified inactive self payloads and unreferenced self archives while retaining replay protection and unrelated state. `frmnt gc --github --cache` separately collects unreferenced verified archive blobs.

An independently verified bootstrap remains usable when the active manager or GitHub credentials are unavailable. The optional Homebrew distribution remains independent of the GitHub release store.

Workflow references:

- [GitHub-hosted runner architecture and labels](https://docs.github.com/en/actions/reference/runners/github-hosted-runners)
- [Protected environments and secrets](https://docs.github.com/en/actions/how-tos/deploy/configure-and-manage-deployments/manage-environments)
- [GitHub Actions workflow triggering behavior](https://docs.github.com/en/actions/how-tos/write-workflows/choose-when-workflows-run/trigger-a-workflow)
- [Release asset downloads and digest metadata](https://docs.github.com/en/rest/releases/assets)
