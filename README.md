# frmnt

Declarative package management for Apple Silicon macOS. frmnt is a Go CLI with a Charm Bubble Tea v2 drift-review interface. It uses the installed Malt or Homebrew backend and a standard literal Brewfile for desired package membership.

## Start with read-only inspection

```sh
# Build from source with Go 1.26.8.
go build -trimpath -o bin/frmnt ./cmd/frmnt
./bin/frmnt version
./bin/frmnt status
./bin/frmnt --backend brew status --json
```

Malt is the default backend. Its independent store uses `MALT_PREFIX` when set, otherwise `/opt/malt`. The Homebrew backend uses `/opt/homebrew` by default. Each backend has its own inventory and managed ownership; the default permanent file is `~/.local/share/frmnt/Brewfile`. The optional shim has its own directory. The project does not automatically activate aliases, replace the user’s existing Malt shim, or migrate packages between stores.

For importing packages already installed, run `frmnt adopt --dry-run` and then `frmnt adopt`. It records the installed direct roots and otherwise unclaimed installed packages in the global Brewfile and records verified ownership of their dependencies, without invoking native package mutations. If the selected store is empty and the other store is populated, adoption selects the populated backend. A successful adoption saves that default backend. Use `frmnt --backend brew adopt` to explicitly adopt Homebrew or `frmnt --backend malt adopt` for Malt. `frmnt status` shows both stores and the selected store's managed count.

For using an existing Brewfile such as `~/Brewfile`, set `paths.brewfile` in YAML configuration. `--file` selects an alternate manifest for a preview or registered project; it does not silently switch the global ownership root. The underlying symlink target is preserved when an explicitly managed manifest is edited.

## Configuration

Default config path `~/.config/frmnt/config.yml` (XDG overrides supported). Keys are optional and defaults are merged. See [config.example.yml](docs/config.example.yml).

```yaml
backend: malt
# frmnt: dedicated Homebrew-based store for projects, exec, and non-system tools (default).
# ephemeral: old temporary-in-system-store mode.
project_store: frmnt
# paths:
#   store: /Users/you/.local/share/frmnt/store
MANAGE_FORMULAE: true
MANAGE_CASKS: true
MANAGE_TAPS: true
MANAGE_APP_STORE: false
MANAGE_VSCODE: false
MANAGE_GO: false
MANAGE_CARGO: false
MANAGE_NPM: false
MANAGE_UV: false
MANAGE_KREW: false
cache:
  warn_gib: 5
  prompt_gib: 10
```

Optional ecosystem management requires its external tool (`mas`, `code`, `go`, `cargo`, `npm`, `uv`, `kubectl-krew`) available on PATH. Inventory failures block reconciliation. These tools share their own stores independently of the selected native prefix. frmnt protects identifiable native package-manager providers and optional ownership retained by either backend's project state.

## Common commands

These commands may change package state when actually invoked. Begin with `--dry-run` or `status` / `plan` and inspect reported blockers.

| Command | Behavior |
|---|---|
| `frmnt init` | Create the default managed Brewfile if absent |
| `frmnt adopt --dry-run` / `frmnt adopt` | Import installed packages in place and record the default backend |
| `frmnt install jq` | Declare and install a formula |
| `frmnt install --cask firefox` | Declare and install a GUI cask if cross-backend artifact checks permit |
| `frmnt uninstall jq` | Drop its declaration and remove eligible owned orphan dependencies |
| `frmnt plan --json` | Read-only structured reconciliation plan |
| `frmnt apply` | Reconcile desired state and verified managed orphans |
| `frmnt apply --adopt-all` | Declare eligible drift roots |
| `frmnt apply --prune` | Preview and explicitly confirm removal of eligible drift |
| `frmnt apply --select` | Open Bubble Tea fuzzy multi-select drift review |
| `frmnt edit` | Edit the Brewfile, then apply explicitly |
| `frmnt exec jq -- --version` | Run a cached temporary formula-provided command |
| `frmnt exec --formulae=jq,yq -- ./script.sh` | Run a command with selected installed keg paths |
| `frmnt exec --ephemeral cowsay Hello` | Release the temporary claim and collect its verified unneeded closure when the session is proven inactive |
| `frmnt exec --keep jq -- --version` | Promote the tool to the permanent Brewfile |
| `frmnt gc` | Collect system managed orphans and always clear the frmnt project/exec store |
| `frmnt gc --cache` | Clear the frmnt store and explicitly confirm native stale cache/version cleanup |
| `frmnt project add /path/to/project` | Register its Brewfile and protect shared project roots |
| `frmnt run -- command` / `frmnt shell` | Registered project execution environment |
| `frmnt project move OLD NEW` / `frmnt project remove PATH` | Relocate or unregister project claims |
| `frmnt gc --projects` | Empty only the frmnt project/exec store |
| `frmnt store status` / `frmnt store init` | Inspect or initialize the frmnt project/exec store |
| `frmnt history` / `frmnt restore ID --dry-run` | Inspect journal and preview restoring previous desired bytes |
| `frmnt leases` | Inspect active, retained, stale, or unknown execution protection |
| `frmnt upgrade [NAME]`, `frmnt update` | Explicit package and metadata updates |
| `frmnt pin NAME`, `frmnt unpin NAME` | Native explicit pin operations |
| `frmnt services start FORMULA` | Explicit native service controls |

When a bare `exec`/`x` command has multiple provider formulae (for example `go`), an interactive terminal shows a comma-style fuzzy picker; use `--formulae=NAME` for noninteractive selection. Plan output keeps `Retained` summarized to a count; pass `--verbose`/`-v` or `--json` for the full retained list and all inventory warnings. Read-only native-compatible prefix queries and selected `bundle` aliases are supported. Unknown commands are rejected rather than forwarded to another package manager. Use native Homebrew or Malt independently when needed.

## Terminal output

Human output is styled only on an interactive terminal (respect `NO_COLOR` and `TERM=dumb`; `FORCE_COLOR=1`/`CLICOLOR_FORCE=1` force ANSI). The most important state is highlighted first: `frmnt status`/`plan` prints a bold green `All in sync` headline when nothing needs action, or a highlighted `Out of sync` / attention headline with counts and colored `Install`, `Remove`, `Drift`, and `Blocked` groups. Warnings and errors use amber/red labels; package names, paths, and verification state are emphasized. `--json` remains unstyled machine output.

While a native mutation runs on a terminal (install, remove, upgrade, update, cache cleanup), frmnt shows a transient two-part progress panel on stderr: `[1/N] Installing formula NAME`, an animated progress bar tied to package index/total, and the latest line of native backend output below it. The panel is cleared before any final success, error, or prompt output and is omitted on noninteractive/redirected output, `--json`, and dry runs. It respects the actual terminal width, including narrow terminals. Forced colors follow `NO_COLOR` and `TERM=dumb` precedence (they still disable ANSI); tests set `TERM` explicitly.

## Optional shim

```sh
./bin/frmnt shim install --name brew
./bin/frmnt shim env
```

The first command creates only a frmnt-owned file in its dedicated data-directory `shims/`. The second prints a shell command for a deliberate PATH opt-in. An existing `brew` alias or function in Zsh still takes precedence unless the user explicitly changes their own shell configuration. `frmnt shim uninstall --name brew` only removes an exact verified frmnt-owned shim. The original Malt shim is untouched.

## Safety and current limitations

- Homebrew and Malt inventories are independently verified against installed receipts or Malt's local database/physical artifacts before destructive reconciliation. Unverified or incomplete dependencies block unsafe removal. Native Brewfile dynamic Ruby and unsupported options are preserved as errors rather than executed by the wrapper.
- Malt 0.25.9 does not persist cask dependency edges in its schema. Such uncertainty can block automatic removal until dependable evidence is available. Homebrew casks use recorded receipt dependencies when present.
- If the other backend currently manages casks, frmnt conservatively blocks a cask install/removal/upgrade whose artifact disjointness cannot be established. This prevents deleting or replacing another backend's application. A single cask-management backend is the current reliable workflow. The disposable frmnt store rejects cask declarations and service controls entirely.
- Homebrew formula bottle availability is checked for the target and dependency recipes. An explicit `--allow-source` permits source builds. Native dependency fallback behavior and metadata races remain controlled by Homebrew.
- The default `project_store: frmnt` is a dedicated Homebrew-based store at `paths.store` (default `~/.local/share/frmnt/store`). frmnt initializes it with a private `bin/brew` entrypoint linked to the configured Homebrew library, an ownership marker (`.frmnt-store`), and store-private Homebrew user configuration for trust/services env, so `frmnt run`/`shell`, `--project apply/install`, and non-`--keep` `exec`/`x` install project and temporary tools there without touching `/opt/homebrew` or the system Brewfile. Read-only previews (`status`, `plan`, `--dry-run`) never create, initialize, or repair the store; an absent store previews as empty and a damaged/unowned store reports its condition. Provisioning happens only on an authorized mutation; an existing unowned or clone-damaged store requires explicit `frmnt store init` repair, which preserves unrelated files and installed packages. Provider discovery reads the source Homebrew metadata cache (`api/internal/executables.txt`) directly instead of `brew which-formula`, so previews never trigger `brew update` or clone metadata. Casks and service-bearing project declarations are rejected in the disposable store because their shared `/Applications`/launchd artifacts cannot be isolated; legacy casks in the store are retained and reported rather than removed. `frmnt store status` observes the frmnt store independently of the configured routing mode and verifies the source/library/entrypoint layout. `frmnt gc` clears the disposable frmnt store (ignoring project declarations, claims, pins, and disabled kinds) while preserving packages protected by live, retained, or legacy-ambiguous execution leases; `frmnt gc --projects` clears only the frmnt store. Store clearing forces removal of all versions/pins only inside this disposable store. Store clearing asks for confirmation on a terminal; use `frmnt gc --yes` noninteractively. `frmnt gc --json` emits one structured document with `system`, `store`, optional `cache`, and `errors` fields. Packages needed again are reinstalled per project or exec. Ordinary exec/temporary tools cache in the frmnt store until `gc`. A live execution lease from a still-running process protects its package closure; interactive terminal commands are conservatively treated as uncertain because the child shares the terminal foreground group, so frmnt reports `lease retained` and retains its protection until explicit release. `--keep` remains the explicit promotion path into the system store. `project_store: ephemeral` preserves the old temporary-in-system-store behavior for compatibility, carrying project options and prerequisite taps into the temporary request without editing the system Brewfile. Legacy `project_store: brew|malt` GC is scoped to managed packages rather than clearing an arbitrary native prefix. Detached children can escape process groups; after confirming an uncertain process is inactive, release its lease with `frmnt leases release TOKEN --yes` (leases are listed across system and project scopes with explicit scope identity). Ordinary executions with a proven completed process group cache tools for seven days.
- Manifest history restores declarations and reconciles available versions. Homebrew does not provide exact version rollback as a general capability. Native application data is preserved by ordinary uninstall when supported by the cask; `frmnt zap --cask NAME` is an explicit, confirmed Homebrew-only request.
- Optional ecosystems use their own native package manager semantics. The fixture-tested adapters need real integration coverage on an isolated machine with each enabled external tool. Some cask scripts, advanced Bundle options, dynamic Ruby, exact lockfiles, and broad version rollback are outside this release’s supported behavior.

## Development

```sh
go test ./...
go test -race ./...
go vet ./...
```

Implementation is organized into `internal/model`, `config`, read-only and mutation backend adapters, `verify`, `manifest`, `plan`, `state`, `reconcile`, `execenv`, `extensions`, `tui`, `shim`, and the CLI. See [the execution plan](docs/EXECUTION-PLAN.md), the [original decisions](docs/DECISIONS-ORIGINAL.md), and the [implementation status](docs/IMPLEMENTATION-STATUS.md).
