# frmnt

**Declarative packages, project development environments, and one-off tools for macOS.**

## Install

On Apple Silicon macOS, paste this to install the latest signed release with self-management:

```sh
curl -fsSL https://raw.githubusercontent.com/Amanse/frmnt/main/install.sh | sh
```

The installer independently verifies the release manifest with the embedded Ed25519 public key, checks the exact signed archive size and SHA-256, and only then extracts and runs `frmnt self install`. This requires OpenSSL 3 or newer, or Apple Command Line Tools/Xcode with CryptoKit. The script itself is obtained from the trusted repository. Paste the printed line to activate `frmnt` in the current shell, and add it to `~/.zshrc` (or your shell startup file) to keep it on `PATH` in new shells. The installer honors XDG paths and an absolute `FRMNT_CONFIG` environment variable for a custom configuration file. Subsequent commands must use `frmnt --config PATH ...` for that custom file.

```sh
frmnt self status
frmnt self upgrade --dry-run
frmnt self upgrade
```

The installer is plain POSIX shell at [install.sh](install.sh); inspect it before running if you prefer. To build from source with Go 1.26.8 and the macOS Command Line Tools (SQLite uses CGO):

```sh
go build -trimpath -o bin/frmnt ./cmd/frmnt
./bin/frmnt version
```

Alternatively, install the first-party Homebrew formula. Homebrew manages the `frmnt` executable and its updates:

```sh
brew tap Amanse/frmnt
brew install Amanse/frmnt/frmnt
brew upgrade Amanse/frmnt/frmnt
```

The [Homebrew distribution procedure](docs/HOMEBREW-PACKAGING.md) documents tap generation, verification and release automation. For manual signed bootstrap and recovery details, see [Manage frmnt itself](#manage-frmnt-itself).

## What frmnt does

frmnt wraps your installed Homebrew or Malt with a Brewfile-driven workflow. Keep the tools you use every day in a version-controlled manifest, give each project its own requirements, and run a command you only need once without adding it to your permanent setup.

- **Declarative system packages.** Install and uninstall update your Brewfile. Reconciliation installs missing declarations and removes eligible dependencies that frmnt manages and no longer needs.
- **Project development environments.** Commit a Brewfile with your project and enter an environment containing its tools. The default project store lives separately from your everyday packages.
- **One-time execution.** Run a formula-provided command on demand. Cache it, explicitly collect it after use, or promote it into your permanent Brewfile.
- **Homebrew and Malt.** Choose either native backend for permanent packages. frmnt tracks ownership separately for each prefix and leaves Malt's existing shim intact.
- **GitHub releases.** Install verified precompiled CLI tools directly from release assets, declare them alongside your Brewfile, and update them without a native formula.

frmnt is written in Go, with an interactive Charm Bubble Tea interface for choosing providers, browsing/searching packages to install or uninstall, and reviewing package drift. The currently supported platform is Apple Silicon macOS.

## Adopt your existing installation

If your Mac already has packages installed through Homebrew, start with a preview.

```sh
frmnt --backend brew adopt --dry-run
frmnt --backend brew adopt
frmnt status
```

For Malt, replace `brew` with `malt`. Adoption imports installed roots into the configured Brewfile, records ownership of their verified dependencies, and saves the selected backend. Packages are imported in place, so adoption does not reinstall them. Without an explicit backend, frmnt can select a populated alternate backend if the configured one is absent or verified empty.

The default system manifest is `~/.local/share/frmnt/Brewfile`. To use an existing dotfiles Brewfile, set `paths.brewfile` in [your configuration](#configuration) to its absolute path. Preview adoption first so you can review which declarations will be added.

## 1. Your system, declared in a Brewfile

A Brewfile describes the packages that should be present. For example, you could commit the following to your dotfiles repository.

```ruby
brew "git"
brew "jq"
brew "ripgrep"
cask "firefox"
```

```sh
frmnt plan                  # Review missing packages, drift and eligible removals
frmnt apply                 # Reconcile the system with the Brewfile
frmnt install fd            # Add a declaration and install it
frmnt uninstall jq          # Remove the declaration and eligible unused dependencies
frmnt status                # See installed inventory and reconciliation state
```

### Search and manage packages interactively

On a terminal, running `frmnt` with no command opens the package browser directly; `frmnt --help` prints the command reference. You can also run `frmnt browse [QUERY]`, `frmnt search` without a query, or `frmnt install` / `frmnt uninstall` without package names to open the same browser. Installed packages are listed immediately and fuzzy-filtered as you type; typing a query also performs a read-only native search for matching packages, including packages that are not installed yet. Search results from formulae and casks are kept typed separately.

Use `Space` to toggle a pending install (available package) or uninstall (installed package), `Tab` (or `←`/`→`) to cycle the kind filter tabs (all, formulae, casks, taps), and `↑`/`↓` to navigate. When Homebrew metadata is available, each package row shows its short description and developer inline (`Name · description · developer`), or wraps them onto an indented second line on narrower terminals. Installed cask metadata is prefetched in one batched `brew info` call when the browser opens; formula and search-result metadata is fetched lazily only for the focused row. `Enter` opens a scrollable review of all selected packages, including the current reasons any requested removals would be retained or blocked. Press `Enter` again to apply or `Esc` to edit the selection. `Esc` from the browser or `Ctrl+C` cancels the session without changing anything. `Backspace` edits the query and `Ctrl+U` clears it. Pending selections survive new searches and are shown in the footer. Navigation and search never edit the Brewfile or run native mutations. Confirming returns an immutable selection to the CLI, which applies installs before uninstalls through the normal reconciliation engine. Use `frmnt browse --dry-run` to preview the resulting plan instead of applying it. `--project` scopes the browser to the registered project store (unsupported casks/services are rejected consistently with that store).

Edit the Brewfile directly or use `frmnt edit --file PATH`, then apply it. Run `frmnt edit` to open the directory containing your configured system Brewfile in `$EDITOR` (including the target of a dotfiles symlink), or `frmnt edit config` to open the configuration directory. The command opens the directory using the OS opener when no configured editor is available. A package removed from the manifest can be removed from your machine on the next reconciliation, including dependencies frmnt owns when nothing else requires them. The removal result explicitly lists requested packages kept installed because they are still required or protected. Unmanaged packages are shown as drift and are preserved until you explicitly adopt or approve their removal.

```sh
frmnt apply --select        # Interactively choose drift to adopt or remove
frmnt gc --dry-run          # Review eligible system orphans and cached project tools
```

Keep your Brewfile in Git to reproduce package membership on another Mac or review changes over time. Native package versions are rolling releases. Exact dependency version locking and environment-level rollback are outside the current scope.

## 2. Development environments per project

A project can contain a Brewfile alongside its source code. A Go project might declare the following.

```ruby
brew "go"
brew "jq"
brew "ripgrep"
```

From the project directory, register its Brewfile once and run your usual commands.

```sh
frmnt project add .         # Register the project's Brewfile
frmnt --project plan        # Preview the project's required tools
frmnt run -- go test ./...  # Install missing tools and run the test command
frmnt shell                 # Open a shell with the project's formula paths
frmnt --project install shellcheck  # Add a project-only declaration
```

By default, project formulae and temporary tools live in an frmnt-owned Homebrew-based prefix at `~/.local/share/frmnt/store`. A project session receives the relevant installed formula paths. Multiple projects can reuse installed tools, while the global Brewfile and the system backend's package inventory stay separate. The store is a shared package cache, so it does not offer a sandbox or exact per-project version isolation.

```sh
frmnt store status          # Inspect the separate store
frmnt gc --projects --dry-run
frmnt gc --projects         # Confirm collection of disposable project tools
```

Tools needed again are installed when a project runs. Packages in use by live or conservatively retained execution leases are protected from collection. Project casks and launchd service declarations are rejected because their native artifacts can be shared with the host.

## 3. Run something once

Use `frmnt x` (alias `exec`) when you want a tool without declaring it permanently.

```sh
frmnt x cowsay Hello
frmnt x --formulae=jq -- jq --version
frmnt x --formulae=jq,yq -- ./script.sh
```

If an executable has multiple known formula providers, an interactive picker lets you choose one. Specify `--formulae` for an unambiguous provider or in scripts. Provider discovery reads the source Homebrew's existing metadata cache. If it is unavailable, specify a formula explicitly.

The default execution lifetime caches tools in the project store for reuse. To request collection after execution or to promote a tool, choose the corresponding flag before the command.

```sh
frmnt x --ephemeral --formulae=cowsay -- cowsay "Just this once"
frmnt x --keep --formulae=jq -- jq --version
```

`--ephemeral` attempts to collect the now-unneeded tool when process completion is established. `--keep` declares the formula in the system Brewfile. Interactive or uncertain background execution keeps a protective lease until it can be safely released.

```sh
frmnt leases
# After verifying the associated processes have exited:
frmnt leases release TOKEN --yes
```

## 4. Install tools directly from GitHub releases

Use the guided terminal picker to choose an uploaded release asset and an executable from its verified archive.

```sh
frmnt install --github owner/repo
frmnt status --github
frmnt upgrade --github owner/repo
```

For a script or repeatable choice, specify the exact asset template and command export. The example names below are illustrative.

```sh
frmnt install --github owner/repo \
  --asset 'tool_{version}_darwin_arm64.tar.gz' \
  --bin 'tool=tool'
frmnt env                    # prints the PATH opt-in
frmnt x --github owner/repo -- tool --version
frmnt uninstall --github owner/repo
```

frmnt records the recipe in `Brewfile.frmnt` and its resolved identity and SHA-256 in `Brewfile.frmnt.lock`. The original Brewfile remains usable by native Bundle. `apply` uses the locked asset; `upgrade` follows `latest` declarations while exact tag pins stay fixed. Edit the companion to change a pin and then apply. Raw assets can use `--bin 'tool={asset}'` so versioned asset filenames remain upgradeable.

GitHub release packages are independent of the selected Brew/Malt backend. Use `--project` with the GitHub commands to manage an independently registered project's companion, and `frmnt run` or `frmnt shell` to include its release binaries alongside native tools. Projects can have independent versions and collection preserves leased payloads. `frmnt gc --projects --github` deactivates only project release scopes and keeps the project declarations.

Use `--github-auth gh` with an existing GitHub CLI session or `--github-auth env` with a token in the environment when explicitly accessing a private repository. Store credentials outside manifests. `frmnt leases --github` exposes retained process protection, and `frmnt gc --github` collects eligible retired payload generations. Add `--cache` to reclaim verified archive blobs without references. Use `--dry-run` to preview collection.

### Manage frmnt itself

The [installer](#install) is the recommended way to bootstrap a self-managed installation. It verifies the signed release before extraction, then runs `frmnt self install` and prints the full-path activation line.

```sh
eval "$("$HOME/.local/share/frmnt/releases/global/bin/frmnt" env)"
frmnt self status
frmnt self upgrade
frmnt self rollback
frmnt self uninstall
```

Self-management verifies a maintainer-signed release manifest, stages immutable payloads, checks candidate version and compatibility, migrates the stable launcher atomically, and retains verified recovery versions. Ordinary apply, uninstall and collection protect the manager.

For a manual or offline bootstrap, obtain a trusted copy of `install.sh` from the repository and download `frmnt_0.2.5_darwin_arm64.tar.gz`, `release-manifest.json`, and `release-manifest.sig` from the release into the same directory. Verify the signed release before extracting the executable.

```sh
FRMNT_VERSION=v0.2.5 sh ./install.sh --verify-only "$PWD"
tar -xzf frmnt_0.2.5_darwin_arm64.tar.gz
./frmnt self install --from "$PWD/frmnt_0.2.5_darwin_arm64.tar.gz" --yes
eval "$("$PWD/frmnt" env)"
```

Explicit self uninstall deactivates frmnt and its verified owned shims, preserving user state and recovery files. It requires `--keep-packages` when other release packages remain. To reclaim inactive self recovery payloads and their unreferenced archives, use an independently verified bootstrap outside the store to run `./frmnt self purge --dry-run` followed by `./frmnt self purge --yes`. Purge preserves the signed replay-protection record and unrelated user state. See the [maintainer release procedure](docs/SELF-RELEASE.md).

## Configuration

The default config is `~/.config/frmnt/config.yml`. XDG paths are supported, and omitted keys use defaults. Run `frmnt edit config` to open the configuration directory in `$EDITOR` or the OS opener, even when the configuration needs repair. `frmnt edit` opens the system Brewfile directory. See the complete [example configuration](docs/config.example.yml).

```yaml
backend: brew             # brew or malt (default: malt)
project_store: frmnt      # dedicated project/exec store (default)
github_auth: anonymous    # optional gh or env for private releases
paths:
  brewfile: /Users/you/dotfiles/homebrew/Brewfile
  store: /Users/you/.local/share/frmnt/store
  releases: /Users/you/.local/share/frmnt/releases
```

| | Homebrew | Malt |
|---|---|---|
| Select for a command | `frmnt --backend brew status` | `frmnt --backend malt status` |
| Default prefix | `/opt/homebrew` | `$MALT_PREFIX` or `/opt/malt` |
| System ownership | Separate Homebrew scope | Separate Malt scope |

The default dedicated project store uses a separately configured Homebrew executable and its library, even when Malt manages system packages. It requires an available Homebrew source installation. Set `project_store: ephemeral` to use the selected system backend for temporary project execution instead. The legacy `brew` and `malt` project-store choices are supported when distinct from the system backend, with cleanup limited to managed packages.

Formulae, casks and taps are enabled by default. Optional management of App Store apps, VS Code extensions, Go tools, Cargo crates, npm packages, uv tools and Krew plugins can be enabled in the configuration. These integrations require their respective external tools and share the native ecosystems' package stores.

### Using frmnt alongside existing shims

The `frmnt` executable works directly after installation. It does not replace Homebrew or Malt's existing shim or edit shell startup files. An optional, separate frmnt-owned shim can be created explicitly with `frmnt shim install --name brew`; `frmnt shim env` prints the PATH opt-in for that directory. A pre-existing shell alias or function still takes precedence. The original Malt shim is preserved.

## Command reference

| Command | Purpose |
|---|---|
| `frmnt init` | Create the global Brewfile if absent |
| `frmnt edit` | Open the system Brewfile directory in `$EDITOR` or the OS opener |
| `frmnt edit config` | Open the configuration directory, including for repair |
| `frmnt edit --file PATH` | Open a Brewfile in the configured editor |
| `frmnt adopt --dry-run` / `frmnt adopt` | Preview or import existing packages |
| `frmnt status` / `frmnt plan --json` | Inspect inventory, drift and reconciliation |
| `frmnt` / `frmnt browse [QUERY]` | Open the package browser (default on a terminal) |
| `frmnt --help` | Print the command reference |
| `frmnt search` / bare `install` / `uninstall` (terminal) | Open the package browser (with query for search) |
| `frmnt apply --adopt-all` | Declare eligible unmanaged roots |
| `frmnt apply --prune` | Explicitly approve removal of eligible drift |
| `frmnt install --cask firefox` | Declare a system cask, subject to collision checks |
| `frmnt project list` / `frmnt project remove PATH` | Manage project registrations |
| `frmnt project move OLD NEW` | Relocate a registered project |
| `frmnt store init` | Explicitly initialize or repair the dedicated store |
| `frmnt gc` | Collect managed system orphans and eligible disposable-store packages |
| `frmnt gc --cache` | Also confirm stale native cache and older-version cleanup |
| `frmnt history` / `frmnt restore ID --dry-run` | Inspect operation history and preview restoring declarations |
| `frmnt update` / `frmnt upgrade [NAME]` | Explicit metadata or package updates |
| `frmnt pin NAME` / `frmnt unpin NAME` | Control native pins |
| `frmnt services start FORMULA` | Control native system services |

Use `--dry-run` on mutations to inspect the proposed action. `--json` produces structured output, and `--verbose` displays detailed retained packages and inventory warnings. Selected Homebrew `bundle` aliases and read-only prefix queries are supported.

## Safety and current limitations

- Destructive reconciliation requires independently verified native inventory. Incomplete dependency information blocks uncertain removals. Package ownership is tracked by backend and prefix. Cask collisions across native backends and legacy project-store casks are blocked conservatively.
- The dedicated store requires a physical, nonoverlapping owned prefix and a verified layout. Read-only commands do not provision or repair it. Explicit clone repair moves the old checkout into a recoverable `.frmnt-repair-*` directory, preserving unrelated files.
- Execution reservations protect tools during installation and execution. Unknown or retained leases require deliberate release. GC clears eligible disposable-store packages, including unused pinned packages and older versions there, after confirmation.
- Native Homebrew formula bottle availability is checked before installation. `--allow-source` permits builds from source. Native dependency fallback behavior and metadata races remain controlled by Homebrew.
- Brewfiles use a supported literal subset. Dynamic Ruby and unsupported options fail closed. History can restore declarations, but exact binary versions and application data are governed by the native backend.
- Malt's current database does not provide complete cask dependency information. Optional ecosystem adapters and native mutation paths are tested with fixtures. Real integration coverage on a disposable Mac is still needed before considering this project production-ready.

## Development

```sh
go test -race -count=1 -mod=readonly ./...
go vet -mod=readonly ./...
```

The code is organized around verified native inventory, a literal Brewfile parser, a dependency planner, scoped SQLite state, a reconciliation engine, and execution leases. See the [implementation plan](docs/EXECUTION-PLAN.md), [original design decisions](docs/DECISIONS-ORIGINAL.md), and [Homebrew distribution procedure](docs/HOMEBREW-PACKAGING.md).
- GitHub packages currently support arm64 Mach-O executables and regular-file tar.gz/zip archives. The store verifies asset digests, rejects unknown layouts and uses immutable generation receipts. Arbitrary installers are unsupported. Archive GC and self purge verify ownership, protect execution leases and preserve unrelated user state.

## License

frmnt is distributed under the [MIT License](LICENSE).
