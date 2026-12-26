# Homebrew distribution

## Current status

The first-party tap is live at [Amanse/homebrew-frmnt](https://github.com/Amanse/homebrew-frmnt). Its formula currently pins the public, signed v0.2.5 release for Apple Silicon macOS 14.0 and newer. The source license is MIT.

| Release | Signed sequence | GitHub release ID | Archive asset ID |
|---|---:|---:|---:|
| v0.2.5 (live tap) | 6 | 495202824 | 930335699 |
| v0.2.2 (tap seed fixture) | 3 | 493351007 | 923310980 |

The live formula records the verified archive SHA-256 `a8fbaabaac622e2165d04ed95e4b4d150c88a839e2e7c0b7c0e42dcd4765446b` and downloads the exact release tag. The checked-in seed at [`packaging/homebrew/Formula/frmnt.rb`](../packaging/homebrew/Formula/frmnt.rb) remains the initial v0.2.2 fixture (`aca320fb95f3145d6b30830a1e4804750b00edb2622a0d325b2a6f3ea489878c`) used by tests. Homebrew validates the archive against the formula checksum before installation. The tap updater independently verifies the official Ed25519 release proof before deriving that checksum.

## First-party tap

Installation is through the fully qualified formula name.

```sh
brew tap Amanse/frmnt
brew install Amanse/frmnt/frmnt
frmnt version
```

If the Homebrew version requires explicit formula trust, review the formula and use `brew trust --formula Amanse/frmnt/frmnt`. A dotfiles Brewfile can declare the tap and formula explicitly.

```ruby
tap "Amanse/frmnt"
brew "Amanse/frmnt/frmnt"
```

The formula installs the `frmnt` executable in Homebrew's normal keg layout and includes license documentation when present in the archive. It has no post-install action. Homebrew owns upgrades and removal of that executable through `brew upgrade Amanse/frmnt/frmnt` and `brew uninstall Amanse/frmnt/frmnt`. The frmnt-managed release store remains a separate explicit installation with its own verified updater and PATH setup. Choose the lifecycle you intend to use.

## Tap repository

The tap repository at [Amanse/homebrew-frmnt](https://github.com/Amanse/homebrew-frmnt) contains `Formula/frmnt.rb`, the MIT `LICENSE`, the end-user `README.md`, and `.github/workflows/validate.yml`. The formula is updated by pull requests after validation.

The initial seed can be reproduced from the root of the frmnt checkout by creating an empty staging directory and populating it with the reviewed formula, license, and supplied tap files:

```sh
tap_stage=$(mktemp -d)
mkdir -p "$tap_stage/Formula" "$tap_stage/.github/workflows"
cp packaging/homebrew/Formula/frmnt.rb "$tap_stage/Formula/frmnt.rb"
cp packaging/homebrew/tap-files/README.md LICENSE "$tap_stage/"
cp packaging/homebrew/tap-files/.github/workflows/validate.yml "$tap_stage/.github/workflows/validate.yml"
ruby -c "$tap_stage/Formula/frmnt.rb"
printf '%s\n' "$tap_stage"
```

This staging operation requires no package installation or tap registration. The tap workflow validates pull requests targeting `main` and can be dispatched manually on `main`.

## Generate formula updates

The updater is a standalone Go command in the upstream source repository. Given an expected stable tag, it resolves the public latest release, fetches the official signed release proof, checks numeric repository/release/archive identity, verifies the signed tag and compatibility fields, checks the GitHub SHA-256 evidence, and streams the archive to verify its actual size and hash. The archive is discarded without execution. The formula has a fixed MIT license and requires macOS Sonoma or newer on arm64.

An existing formula contains a generated release identity comment. Providing that formula to the updater rejects rollback of the version or signed sequence, same-tag identity or checksum changes, and unexpected manual formula changes. New releases must increase both the semantic version and the signed sequence.

Run from the upstream checkout, writing to a new file so a failed verification cannot truncate the existing formula:

```sh
go run -mod=readonly ./packaging/homebrew --tag v0.2.2 \
  --previous packaging/homebrew/Formula/frmnt.rb > /tmp/frmnt-verified-formula.rb
cmp packaging/homebrew/Formula/frmnt.rb /tmp/frmnt-verified-formula.rb
```

For a later release, replace the tag and use the formula from the checked-out tap as `--previous`. The generator reads the published release anonymously, or with `GH_TOKEN`/`GITHUB_TOKEN` when provided, and writes the generated formula to stdout. It needs no signing private key or tap credentials. The seed formula inside the upstream repository is the initial v0.2.2 fixture. The update workflow reads the current published tap formula instead.

## Automate a verified tap pull request

The source workflow [homebrew-tap-update.yml](../.github/workflows/homebrew-tap-update.yml) accepts a published stable release tag on `main`. Its three jobs run with distinct privileges:

1. Verify the published release and generate its formula against the public tap's exact base commit, then record hashes of both formula files. An unchanged formula is a successful no-op.
2. On a fresh GitHub-hosted arm64 macOS runner, test install, version, audit, upgrade, uninstall and reinstall using a local tap fixture. Check that existing frmnt manifest, configuration, state and unrelated shim fixture contents are unchanged.
3. Recheck the public release and archive identity and the exact tested tap base commit. Use a narrowly scoped tap credential to push a formula-only branch and open a reviewable pull request. Retries reuse an identical existing branch and pull request.

Before enabling the propose job, create a protected GitHub Actions environment named `homebrew-tap` in `Amanse/frmnt`, restricted to `main`, and set the environment secret `FRMNT_HOMEBREW_TAP_TOKEN`. Use a credential restricted to `Amanse/homebrew-frmnt` with repository Contents and Pull requests write access. The verifier and disposable Homebrew test do not need this credential. The release-signing key does not belong in this environment.

After publishing a new signed release, dispatch the update workflow in the source repository with its exact tag.

```sh
gh workflow run homebrew-tap-update.yml --repo Amanse/frmnt --ref main -f tag=vMAJOR.MINOR.PATCH
```

GitHub Actions events created by a workflow's repository token do not normally trigger other workflows. Dispatching explicitly works for both manual and workflow-published releases. Once the tap and credential are configured, set source repository variable `FRMNT_HOMEBREW_ENABLED=true` if automatic handoff from the signed-release workflow is desired. Review and merge the resulting tap pull request through the normal protected branch workflow.

## Validation scope and follow-up

The seed formula matches the official signed v0.2.2 proof. The updater has offline fixtures for forged signatures, wrong repository/release/asset identity, draft or prerelease metadata, missing or mismatching GitHub digests, corrupted downloads, version/sequence rollback and edited formulae. Homebrew lifecycle validation runs on a disposable GitHub-hosted Apple Silicon macOS runner and intentionally refuses to run on the user's development Mac.

The first live distribution run completed on 2026-12-26. Source workflow run `51950350031` verified the signed v0.2.5 release, exercised install/version/audit/upgrade/uninstall/reinstall from v0.2.2 to v0.2.5 with unchanged frmnt package state, and opened tap pull request [#2](https://github.com/Amanse/homebrew-frmnt/pull/2). The tap pull request validation (`51950587219`) and main-branch validation (`51951333496`) also passed, verifying the 0.2.5 lifecycle and unchanged frmnt package state. The pull request was merged into the tap's `main` branch.

The packaged formula can now undergo broader disposable native backend tests, including pure Homebrew, pure Malt, both installed, and the dedicated project store. Confirm native-owned frmnt stays protected when reconciliation runs from the formula executable. A conventional source formula and architecture-specific Homebrew bottles are a later step after the binary tap and release workflow are stable.

References

- [Creating and maintaining a Homebrew tap](https://docs.brew.sh/How-to-Create-and-Maintain-a-Tap)
- [Homebrew Formula Cookbook](https://docs.brew.sh/Formula-Cookbook)
- [GitHub-hosted Apple Silicon runners](https://docs.github.com/en/actions/reference/runners/github-hosted-runners)
- [Events that trigger workflows](https://docs.github.com/en/actions/how-tos/write-workflows/choose-when-workflows-run/trigger-a-workflow)
