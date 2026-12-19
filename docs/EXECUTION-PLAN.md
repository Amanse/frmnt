# frmnt — implementation execution plan

December 19, 2026 · Automated review batches

## Product decisions

Working name `frmnt` (ferment). `yeast` has existing software uses; there was no matching Homebrew formula or cask for either name during the check. No name reservation or global uniqueness is implied.

The edited decision document is the source for all retained behavior. These updates supersede its Rust and single-backend assumptions.

- Go 1.26.8, single Apple Silicon macOS binary. Standard `go test ./...`, `go vet ./...`, gofmt and committed module metadata. Keep Go and dependencies project-local during development.
- Charm's Bubble Tea v2 (`charm.land/bubbletea/v2`), Bubbles v2 and Lip Gloss v2 for drift review. Use the Elm-style model/update/view loop with a pure plan input and selection output. Check current module versions and minimum Go requirements when adding the UI dependency. ([Bubble Tea](https://github.com/charmbracelet/bubbletea), [Bubbles](https://github.com/charmbracelet/bubbles))
- Default app data and Brewfile in `~/.local/share/frmnt/`; YAML config in `~/.config/frmnt/config.yml`; state database in `~/.local/state/frmnt/`. Honor explicit paths and XDG overrides. No automatic edits to `~/Brewfile`; import/link it only when explicitly requested. Preserve comments and links on managed manifests.
- Default backend Malt, whose separate store already exists independently of Homebrew. Honor an existing absolute `MALT_PREFIX` or configured Malt prefix, otherwise use Malt's `/opt/malt`. Optional `backend: brew` uses native Homebrew's standard supported prefix `/opt/homebrew`. A custom Homebrew prefix is an explicit advanced configuration and requires a verified existing backend; no relocated bottle guarantee. Choosing Malt satisfies the default separate-store request without building a third package store. The user may configure each backend separately and switch profiles, with explicit selection and no implicit migration or installation.
- Support formulae, casks, taps and eventually all supported Bundle ecosystems. Config has per-kind flags (`MANAGE_FORMULAE`, `MANAGE_CASKS`, `MANAGE_TAPS`, `MANAGE_APP_STORE`, `MANAGE_VSCODE`, `MANAGE_GO`, `MANAGE_CARGO`, `MANAGE_NPM`, `MANAGE_UV`, `MANAGE_KREW`, etc.). Formula/cask/tap management enabled initially. Optional ecosystems are disabled unless selected and their backend support is implemented. Where Malt does not implement a type (including App Store and VS Code), use an explicit separate ecosystem adapter in a later phase, never its implicit Homebrew fallback. Disabled/unsupported declarations remain preserved and protected. Enabling an unsupported ecosystem is an explicit validation error, never silent cleanup.
- No `brew native` or arbitrary command passthrough. Known read-only native commands use explicit allowlisted mappings. Unsupported managed mutations fail with an explanation and never fall through into Malt's native brew delegation. Native executables remain independently available outside frmnt.
- `frmnt shim install --name brew|malt` is optional, explicit and idempotent. Install only into frmnt-owned directory and emit shell setup guidance. Existing aliases, Stow files, Malt shim and Homebrew/Malt executables remain untouched. Default direct entrypoint is `frmnt`; with the current Zsh `brew` alias, ordinary PATH precedence alone cannot select our shim. The installation workflow must expose alias precedence and a deliberate per-session opt-in. No overwrite, automatic alias removal or auto-shim activation. Support `frmnt shim uninstall` removing only verified frmnt-owned files. A generated shim invokes absolute frmnt and explicitly selects its intended backend. No chaining through a backend shim.
- Cache thresholds configurable, default 5 GiB warning and 10 GiB prompt after a safe successful install/update. Calculate only backend-confirmed cache directories. Prompt once per operation on a terminal; noninteractive commands report warning and exit normally. `frmnt gc --cache` explicitly cleans safe targets. Normal orphan collection follows package removal and temporary expiry. Warn and confirm for unexpectedly expanded drift/destructive plans.
- `frmnt apply` is explicit, no daemon. Drift review offers import all, remove all eligible drift, or open TUI with fuzzy search, Space to select, Enter to confirm. Protected/unsupported drift remains visible with reason. No destructive change occurs from TUI navigation. Noninteractive drift is reported with JSON/text and explicit policy flags.

## Backend boundaries and open compatibility risks

Each snapshot belongs to exactly one backend + resolved prefix. Model package identifiers by kind/name, and scope local claims and state to snapshot identity. Never combine stores' graphs: an installed Homebrew dependency cannot prove a Malt dependency is present. An identical cask can still collide in `/Applications`; use both backend receipts and cask application destination to identify cross-backend conflicts before future mutation. Store-switch workflow must review migration, links, persistent services, same-name binaries and cask artifacts before any removal.

Homebrew backend uses explicitly configured native absolute path; on this Mac `/opt/homebrew/bin/brew`. Malt backend uses `/opt/homebrew/bin/malt` (vendor cask executable) or configured absolute path, and explicit `MALT_PREFIX` and `MALT_BREW_PATH=/opt/homebrew/bin/brew`. Malt's unsupported commands can delegate to Homebrew. Accordingly use only Malt-supported commands for the selected operations, never ask Malt to forward `brew info` flags. Avoid `brew` found from PATH. Verify executable identities and recursion before production mutation.

Homebrew uses `info --json=v2 --installed`, `tap`, native dependency/launchd and future explicit targeted uninstall. Installed keg runtime dependencies are preferred, with native receipt `full_name` identity kept distinct from user-facing aliases. Homebrew may hide rack/cask loading exceptions and normalize missing receipt install intent to false. Cross-check typed native lists now; verify actual installed formula and cask receipts, intent presence, and the resolved executable/prefix identity before any destructive plan. Suppress implicit autoremove/cleanup during managed mutation where supported. Bundle cleanup resets the global trust store and will not be used as a blanket GC primitive. Malt uses `list --json`, `tap --json`, and `deps FORMULA --installed --json` for formula relationships and installed receipt detail as supported. A fresh Malt prefix can return successful empty stdout. Malt v0.25.9 also catches some per-section SQLite prepare/step failures and emits empty or partial arrays, including in its quiet list command. Corroborating typed listings helps detect inconsistent observations but cannot establish completeness by itself. Before permitting Malt deletion, independently verify installed receipts and database integrity/read coverage with a read-only, version-aware adapter; surface uncertainty to the planner and block destructive actions when it cannot prove a complete view. Unknown cask or formula dependency metadata protects the affected scope. `malt run` may be considered in the exec phase only after its caching and dependency claims are proven. Both adapters must distinguish query failure and missing knowledge from confirmed emptiness.

Sources: [Homebrew inventory](https://docs.brew.sh/Homebrew-Inventory-and-SBOM), [Bundle](https://docs.brew.sh/Brew-Bundle-and-Brewfile), [Malt](https://github.com/indaco/malt).

## Go package boundaries

```mermaid
flowchart TD
    CLI[cmd/frmnt] --> Config[internal/config]
    CLI --> Reconcile[internal/reconcile]
    CLI --> UI[internal/tui: Bubble Tea]
    Reconcile --> Manifest[internal/manifest]
    Reconcile --> Plan[internal/plan]
    Reconcile --> State[internal/state]
    Reconcile --> Backend[internal/backend]
    Plan --> Model[internal/model]
    UI --> Model
    Backend --> Brew[backend/homebrew]
    Backend --> Malt[backend/malt]
    Brew --> Runner[internal/command]
    Malt --> Runner
    Runner --> Native[Absolute native executables]
```

`internal/model` is a dependency-neutral contract. Config and commands are pure discovery/direct process primitives; adapters translate backend-specific observations. Manifest, plan and TUI models should be independently testable. A later execution layer is the only code that commits changes. Separate package ownership allows affordable agents to implement and review narrow units without needing the entire project in context.

## Shared contract and review workflow

The baseline contains `internal/model`: `Backend`, `ID`, `Package`, `Snapshot`, `Reader`, `Command`, `Result`, `Runner`. Use this across first-batch branches. Keep each phase to one focused package, tests and any explicitly assigned files. No cross-branch feature dependencies in batch 1. A snapshot must distinguish unknown pin/intent and incomplete edges from false or empty. Do not add mutation methods to Reader before review.

Per phase: start from latest reviewed base, commit changes on its own branch in a linked worktree, run gofmt and `go test ./...` / `go vet ./...`, show file summary, tests, limitations, and attach worktree. No pushes. An independent review agent reports severity-ranked findings. Fix blockers, rerun tests, merge reviewed branches into local main, and proceed automatically. Keep every branch available for audit. No human approval pause.

## Gate 1 — foundation and two read-only adapters (parallel review now)

| Phase | Branch | Owned files | Scope | Completion checks |
|---|---|---|---|---|
| 1.1 | `review/01-config` | `internal/config/`, `internal/command/` | Defaults and strict YAML config, path resolution without writes, validate backend/flags/thresholds; context-aware direct command runner | Missing config defaults, explicit backend, existing Malt prefix, invalid paths/unknown keys/negative thresholds, cancellation and environment override; no shim or native mutation |
| 1.2 | `review/02-homebrew` | `internal/backend/homebrew/` | Native installed inventory parser and Reader, conservative identity and recorded dependencies, tap observation | Fixture coverage for aliases, multiple kegs, pins, dependency root flags, cask metadata, corrupt JSON, duplicate IDs, failed commands, non-empty taps. No package mutation |
| 1.3 | `review/03-malt` | `internal/backend/malt/` | Malt Reader with scoped environment, native list/deps/tap output and conservative dependency completeness | Fixtures for formula/cask collisions, malformed/empty output, failed query, prefix env, native output variations, no fallback into Homebrew. No package mutation |

All three can be written by affordable, lower-reasoning GPT coding agents independently because shared interfaces are frozen. A reviewer checks test coverage and unknown-data semantics. Baseline has no installed CLI behavior yet. Keep the approved original decisions document beside the plan for later detailed requirements.

## Gate 2 — read-only CLI, manifests and drift planner

| Phase | Isolated task | Depends on | Acceptance |
|---|---|---|---|
| 2.1 | Wire `cmd/frmnt` with help/version/config/status JSON and backend selection | Gate 1 | Test fake runners, no writes, both backend labels, explicit errors; no native command fallback |
| 2.2 | Standard Brewfile parser/renderer with source spans | Shared model | Literal DSL entries, multi-line options, comments, CRLF, quoted strings, trust, disabled entries; unsupported Ruby diagnostic blocks cleanup. Never evaluate arbitrary Ruby in status |
| 2.3 | Atomic manifest target editor | 2.2 | Snapshot/hash conflict, symlink target preservation, same-directory temp rename; fixture only, no Mac Brewfile changes |
| 2.4 | Pure graph/plan/diff package | Gate 1, 2.2 | Installed closure, known/unknown edges, shared dependencies, zero-root drift, disabled types, stable deterministic plans; no native mutation |
| 2.4b | Complete-inventory verification contract | Gate 1 | Explicit completeness signal, Malt read-only DB/receipt evidence including unregistered tap identity, Homebrew installed formula and cask receipts including intent presence, actual native executable/prefix identity, and tests that uncertain inventory cannot authorize removal |
| 2.5 | CLI plan/status adoption preview | 2.1, 2.4 | Idempotent read-only status, nonzero incomplete data, stable fingerprint, fixture golden JSON and readable text |

Review parser and graph independently, then review read-only integrated status with both actual backends. Unknown data blocks destructive plan eligibility.

## Gate 3 — Bubble Tea review and mutation preparation

| Phase | Isolated task | Depends on | Acceptance |
|---|---|---|---|
| 3.1 | Bubble Tea drift model | 2.4 | Search, Space select, all/none, navigation, Enter returns selection, Esc cancel; protected rows disabled with reasons; test Update without terminal |
| 3.2 | Render TUI and CLI mode routing | 3.1, 2.1 | Lip Gloss layout, resize/scroll, accessibility and readable colors, no destructive terminal side effects; noninteractive fallback |
| 3.3 | SQLite operation journal and per-backend OS lock | Shared model | Durable operation steps, versioned schema, safe concurrent lock, restart recovery, existing state never silently discarded |
| 3.4 | Backend mutation interfaces and fake backend | Gate 1, 3.3 | Explicit command allowlists, dry-run, source/install controls, cask collision preflight, no forced dependent bypass; test only against fake runner |

Gate review shows TUI preview and typed fake operation plans. No real package changes yet.

## Gate 4 — reconciliation, lifecycle and cleanup

| Phase | Isolated task | Acceptance |
|---|---|---|
| 4.1 | Desired-state apply/install and recovery | Publish manifest and journal before native actions; failed install preserves desire; skip removals when verification fails. Test interruption and reapply |
| 4.2 | Remove/GC engine | Reverse dependency order, live refresh, managed-only routine cleanup, explicit drift policy, no native blanket cleanup or trust reset; protect ambiguous data and pins |
| 4.3 | Brew mutation adapter | Correct typed formula/cask calls, native side-effect suppression, preserved services and trust; fake integration before disposable real tests |
| 4.4 | Malt mutation adapter | Only native Malt operations, explicit prefix, no fallback, native rollback observations and cask artifact conflicts; fake integration before disposable real tests |
| 4.5 | Upgrade and cache thresholds | Deliberate updates, source warnings, 5/10 GiB behavior and TTY/noninteractive cases; no cleanup of active kegs |

Use fake backends or disposable fixtures for all mutating tests. Actual activation and changes to the Mac package policy are a separate deployment operation.

## Gate 5 — exec, projects and optional ecosystem expansion

| Phase | Isolated task | Acceptance |
|---|---|---|
| 5.1 | Temporary claims/leases | expiry, crashes, concurrency, promotion, ownership union; tests with fake clock and process identity |
| 5.2 | Exec runner | native provider discovery, specific keg path, no implicit install after lock release, child exit/signal/pipeline handling, cached/ephemeral/keep semantics, comma-style interactive provider chooser for ambiguous bare commands on a terminal (`--formulae` and noninteractive candidate-list fallback) |
| 5.3 | Project registry and run/shell | independent scopes, stale paths, relocation, shared roots, conflicting declarations, explicit trust |
| 5.4 | Package type extensions | one ecosystem per branch, feature flag, real inventory and install/remove semantics, scope tests; disabled types untouched |
| 5.5 | Services, history and final integration | manifest restore, service stop/start ownership, failure recovery, complete cross-backend simulation |

## Gate 6 — shipping and optional shim

| Phase | Isolated task | Acceptance |
|---|---|---|
| 6.1 | Shim generator | dedicated directory, absolute frmnt/backend selection, refusal for foreign files/symlinks, uninstall verified own entry only, alias precedence report |
| 6.2 | Upgrade/release integration | signed/reproducible artifact strategy, darwin/arm64 smoke test, `go vet` and integration tests, no changes to old shim |
| 6.3 | Adoption on this Mac | review of Brewfile import and each prefix, conflict detection, wrapper standalone trial, policy update and optional shim during a separately authorized deployment |

## Amendments after initial integration (December 20, 2026)

These amend the phases above without changing the retained behavior in `DECISIONS-ORIGINAL.md`.

- **Adoption command (`frmnt adopt [--dry-run]`)** — Imports already-installed packages into the global managed Brewfile and ownership state **in place**, without invoking any native install, upgrade, uninstall, trust or cleanup operation. Verified receipt install intent selects direct roots; otherwise-unclaimed installed packages are also declared so adoption cannot make them newly disposable. Existing declarations, comments, options and project/temporary claims are preserved. Before publishing, inventory is re-observed and the manifest identity is re-checked; inventory changes abort without writes. If the configured store is empty and the other verified store is populated, adoption selects the populated backend (for example Homebrew when Malt's separate store is empty) and saves it as the default backend; `--backend brew|malt` overrides auto-selection. `frmnt status` reports the selected store and managed count and summarizes the other backend; empty selected stores point at the adoption dry-run.
- **Ambiguous exec providers: comma-style chooser** — `frmnt x COMMAND` / `frmnt exec COMMAND` must keep preferring a unique installed provider and must never choose by ambient `PATH`. When a bare command resolves to more than one provider (for example Homebrew `which-formula go` returning `go`, `go@1.23`, `go@1.24`, `go@1.25`, `go@1.26`), an interactive terminal session presents a single-select fuzzy provider picker modeled on the Nix `,` (comma) program: type to filter, `↑`/`↓` navigate, `Enter` choose and run, `Esc` or `Ctrl+C` cancel with no lease, manifest edit or install. Candidates show kind/name and whether they are installed. `--formulae=NAME` remains the explicit noninteractive bypass. When output is noninteractive (or `--json`/no TTY), the command fails with the full candidate list and an actionable `--formulae=`/terminal message instead of prompting.
- **TUI scope** — Bubble Tea v2/Lip Gloss v2 remains the only interactive UI layer, with pure models tested without a terminal and no destructive side effects from navigation. Gate 3's drift review (`frmnt apply --select`) keeps its import/remove mode toggle, fuzzy search, Space selection, protected rows with reasons, Enter submit and Esc cancel; the provider picker above is a second small single-select TUI model in `internal/tui`. Both restore the terminal on exit and are terminal-only, with explicit noninteractive fallbacks.
- **Actionable errors and concise default output** — Normal human output lists only actionable plan groups (`Install`, `Remove`, `Drift`, `Blocked`); `Retained` is summarized as a count and shown in full only with `--verbose`/`-v` or `--json`. An unavailable/unconfigured other backend (for example a missing `/opt/malt` prefix) is hidden unless `--verbose`; a populated available backend is still reported. Repetitive per-package inventory warnings are grouped into one summary line with the package count; `--verbose` and `--json` retain the complete original warnings. JSON schemas stay complete and unchanged. Error paths state the failed object, the concrete cause, and the exact remediation in a short message rather than dumping plans or package inventories.
- **Bottle compatibility map** — The Homebrew bottle tag map must track current macOS release codenames (added macOS 27 `arm64_golden_gate` after macOS 27.3 was reported as unknown). An unrecognized macOS version fails closed with a message that says frmnt's bottle map needs updating; `--allow-source` is offered only as the explicit source-build opt-in, not as the primary explanation. Offline/fixture tests must cover the current release tag and the unknown-version error text.
- **System store vs project/temporary store** — The main Brewfile governs only the system store. Registered project Brewfiles are never silently desired in the system store and no longer create system drift or system ownership. `project_store` in YAML selects how project and temporary tools are stored:
  - `frmnt` (default): project/exec/non-system tools use a dedicated frmnt-owned Homebrew store under `paths.store` (default `~/.local/share/frmnt/store`). `frmnt store init` bootstraps a private `bin/brew` entrypoint linked to the configured Homebrew library; `frmnt store status` reports ready/prefix/inventory. Project/exec commands auto-initialize it. Provider discovery uses source Homebrew metadata rather than store `brew which-formula`, preventing `brew update --auto-update` from cloning a full Homebrew repository into the disposable store; if such a clone is found, `store init` repairs `Library/Homebrew` back to the shared library link, removes clone artifacts, and preserves installed Cellar packages. `frmnt update` against the store is a no-op because metadata is shared. `frmnt run`/`shell`, `--project apply/install`, and non-`--keep` `exec`/`x` reconcile and lease inside this store; system Homebrew/Brewfile are untouched. `frmnt gc` always clears the disposable frmnt store (ignoring project declarations, claims, pins and retained leases, while a live non-retained lease protects its package closure) and also collects system managed orphans; `frmnt gc --projects` clears only the frmnt store. Packages deleted by gc are reinstalled on demand by project/exec. `--keep` still promotes explicitly into the system store.
  - `ephemeral` (legacy compatibility): `frmnt run`/`shell` install missing project roots temporarily in the system store with `--skip-link`, protect them with a lease, and after a clean exit remove only packages newly added during that session. Pre-existing system packages are reused and never removed. Interactive/uncertain sessions still retain their lease conservatively until explicitly released.
  - `malt` or `brew` (legacy dedicated backend, validated to differ from `backend`): project `run`/`shell`, `--project apply/install`, and non-`--keep` temporary `exec`/`x` operate in that dedicated store/prefix. `frmnt gc --projects [--dry-run] [--yes]` plans removal of every package in the project store. `frmnt project remove` no longer implicitly runs system GC.
  - A legacy package installed into the system store by an older project operation becomes a managed package with no system declaration, visible as an explicit removal candidate rather than an implicit desired root; `frmnt gc` collects it.
- **Lease reaping and conflict scoping** — Execution leases record process start identity and are checked against `/bin/ps` before package mutations and previews. A lease whose PID is absent or has a different start time is stale and is reaped automatically; unknown checks stay conservatively active, and `frmnt leases` labels active/retained/stale leases. Leases explicitly retained after interactive, signal, error, or background-uncertain execution carry a `Retained` marker and are never auto-reaped; they require `frmnt leases release TOKEN --yes`. Interactive TTY executions are always treated as uncertain because the child shares the terminal foreground group; the warning now names that reason. Active leases only block package changes whose install, remove, or promotion set overlaps the lease's protected package closure; unrelated installs/cleanup proceed, and `frmnt gc --projects` retains leased closures while clearing other packages. Conflict errors name the leased package and lease token.
- **Terminal formatting and live mutation progress** — Human CLI output uses semantic ANSI emphasis on interactive terminals only (`NO_COLOR`/`TERM=dumb` disable, `FORCE_COLOR`/`CLICOLOR_FORCE` force; `--json`, redirected output and tests stay plain). `status`/`plan` lead with a bold green `✓ All in sync` headline when the verified plan has no pending actions, otherwise a highlighted `Out of sync`/attention headline with counts; plan groups, package names, warnings and errors are color-coded. During native package mutations (install/remove/upgrade/update/cache cleanup) a transient terminal progress panel on stderr shows `[i/N] Action kind name`, an animated bar tied to package progress, and the latest streamed native output line, clearing before final results. Non-TTY/JSON/dry-run output keeps the existing buffered behavior; `model.Runner` gains no required method (streaming uses an optional `RunStream` interface implemented by `command.ExecRunner`).

## Hand-off template for any coding agent

- Assigned phase and owned file paths.
- Required input types and output contract from reviewed base.
- Exact acceptance cases and fake fixtures. Implement only that scope.
- Restrictions: no native mutation, no silent fallback, no unrelated formatting or dependency changes.
- Commit branch locally, run checks, report commit hash, tests and remaining limitations. Wait for review.
