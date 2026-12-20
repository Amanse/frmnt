# Homebrew distribution plan

## Goal

Distribute the single `frmnt` executable through a first-party Homebrew tap. Installing or upgrading the formula should install the wrapper only. The user's package manager, Brewfile, existing Malt shim, ownership database and shell configuration retain their normal lifecycle under frmnt's explicit commands.

The initial target is Apple Silicon macOS, matching the supported runtime. The source repository is currently private. Choose whether to keep the package for authenticated distribution or make an appropriately licensed public release before creating a public tap or submission to Homebrew/core.

## Phase 1 — Release artifact (current release)

- Use a versioned Git tag and matching `frmnt version` output.
- Produce a `darwin/arm64` release archive and SHA-256 checksum file. Build with Go 1.26.8, `CGO_ENABLED=1`, Apple Command Line Tools, and locked module dependencies because the state layer uses `go-sqlite3`.
- Test the exact archive by extracting it and running `frmnt version` and `frmnt help`. Test that installation by copying the executable has no post-install actions.
- Record the source commit, minimum tested macOS version and fixture/integration test status in release metadata. Establish a reproducible macOS CI build before inviting wider use.

## Phase 2 — First-party tap

Recommended repository name `Amanse/homebrew-frmnt`, with `Formula/frmnt.rb`. Before public distribution, decide licensing, repository visibility and signing. A private source release requires authenticated artifact delivery. Do not embed credentials in the formula or URL. A public tap must use a publicly downloadable release archive or public source artifact. The repository can remain private while the packaging model is evaluated.

Start with an Apple Silicon binary formula using the versioned release archive and recorded SHA-256. The following is a template, with the version and checksum filled by the release process.

```ruby
class Frmnt < Formula
  desc "Declarative packages, project environments, and one-off tools for macOS"
  homepage "https://github.com/Amanse/frmnt"
  url "https://github.com/Amanse/frmnt/releases/download/vVERSION/frmnt_VERSION_darwin_arm64.tar.gz"
  version "VERSION"
  sha256 "RELEASE_ARCHIVE_SHA256"
  depends_on :macos
  depends_on arch: :arm64

  def install
    bin.install "frmnt"
  end

  test do
    assert_match version.to_s, shell_output("#{bin}/frmnt version")
    assert_match "Usage", shell_output("#{bin}/frmnt help")
  end
end
```

Add the chosen SPDX license identifier when the license is established. The formula intentionally has no post-install, shim activation, package migration or cleanup action. It installs only `bin/frmnt`. Users select an already installed native backend when using frmnt.

Expected installation command after the tap is created and its release artifact is accessible.

```sh
brew install Amanse/frmnt/frmnt
```

For a dotfiles Brewfile, declare the tap and formula explicitly.

```ruby
tap "Amanse/frmnt"
brew "Amanse/frmnt/frmnt"
```

## Phase 3 — Package validation and updates

1. On an isolated macOS Apple Silicon runner, validate the exact archive checksum and run `brew audit --strict`, `brew install`, and `brew test` against the formula. Test `brew upgrade`, `brew uninstall` and reinstall with a temporary frmnt config. Confirm the binary reports the correct version and existing manifests, state files, and independently installed Malt shim remain intact.
2. Add tag-triggered release CI. Build and test before uploading the platform archive and checksums. Reject tag/version mismatch and missing checksums.
3. Automate a tap pull request updating `version`, `url` and `sha256` only after the release asset is published and verified. Review the formula and run the tap tests before merge.
4. Test system-only Homebrew, Malt-only with separate source Homebrew, both backends and the default project store on disposable macOS machines. Ensure installing frmnt through Homebrew does not introduce a self-removal or upgrade hazard when frmnt adopts a system Brewfile.

## Phase 4 — Source formula and bottles

Once public source distribution is available and the project has stable CI, consider a conventional source formula with a versioned source tarball, `depends_on "go" => :build`, CGO enabled, and Homebrew's standard Go build flags. The tap can build architecture-specific bottles from the formula and publish them after tests pass. Maintain the arm64 constraint until other architectures are supported and tested. Homebrew/core submission is a separate decision after stability, licensing and acceptance requirements are satisfied.

References

- [Creating and maintaining a Homebrew tap](https://docs.brew.sh/How-to-Create-and-Maintain-a-Tap)
- [Homebrew Formula Cookbook](https://docs.brew.sh/Formula-Cookbook)
- [Language-specific formula guidance](https://docs.brew.sh/Language-Specific-Formulae)
- [Homebrew checksum requirements](https://docs.brew.sh/Checksum-Requirements)
