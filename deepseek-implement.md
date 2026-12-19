# DeepSeek implementation log

Branch: `deepseek-code` (branched from `main` at `81dd676`).

This file tracks every implementation change made on this branch so the work can be reviewed and continued without reading the full chat transcript.

## Commits on this branch

- `d8656f9` — Add package adoption, provider picker, and concise diagnostics.
- `678847f` — Hide unavailable other backend unless verbose.
- `1423825` — Add frmnt project Brewfile and report project manifest in results.
- `a9b76a3` — Separate project tools from the system store with ephemeral or dedicated project store, plus `gc --projects`.

## Implemented details

### 1. In-place adoption (`frmnt adopt`)

Files: `internal/reconcile/adopt.go`, `internal/reconcile/adopt_test.go`, `internal/cli/adopt.go`, `internal/config/backend.go`, `internal/config/backend_test.go`, `internal/cli/cli.go`, `internal/cli/operations.go`, `internal/manifest/manifest.go`.

- `frmnt adopt [--dry-run]` imports already-installed packages into the global managed Brewfile and ownership state without invoking native install/upgrade/uninstall/trust/cleanup operations.
- Verified receipt install intent selects roots; otherwise unclaimed installed packages are also declared so adoption does not make them newly disposable.
- Existing declarations, comments, options and project/temporary claims are preserved. Inventory is re-observed and manifest identity re-checked before publishing; any change aborts adoption without writes.
- If the configured store is empty and the other verified store is populated, adoption auto-selects the populated backend (for example Homebrew when Malt's store is empty) and saves it as the default backend. `--backend brew|malt` overrides auto-selection.
- `config.SaveBackend` preserves YAML comments/settings while updating `backend:`.
- `manifest.Document.AddTrusted` records existing third-party trust as `trusted: true`; never mutates trust.
- `status` reports selected store, managed count and a concise summary of the other backend. Empty selected stores point at the adoption dry-run; empty `list` prints the same hint to stderr.
- Version bumped to `0.1.1-dev`.

### 2. Comma-style provider picker for ambiguous exec providers

Files: `internal/tui/provider.go`, `internal/tui/provider_test.go`, `internal/cli/operations.go`, `internal/cli/cli_test.go`, `README.md`, `docs/EXECUTION-PLAN.md`.

- `providerCandidates` gathers installed providers first, then Homebrew `which-formula` candidates, preserving installed flags.
- Unique provider is used directly; multiple providers open a fuzzy single-select Bubble Tea picker on an interactive TTY (`internal/tui.SelectProvider`).
- Picker: type to fuzzy filter, `↑`/`↓`/`Ctrl+P`/`Ctrl+N` navigate, `Enter` choose, `Esc`/`Ctrl+C` cancel. It shows package name, kind and installed/not-installed status; alt-screen and width truncation; pure model tested without a terminal.
- Selection occurs before any lease, init, manifest edit or install. `--formulae=NAME` stays the explicit bypass. Non-TTY/`--json` callers receive the full candidate list and an actionable error.
- Noninteractive smoke: `5 providers for go (go, go@1.23, go@1.24, go@1.25, go@1.26); use --formulae=<name> ...`.

### 3. Concise default output, actionable errors, macOS bottle map

Files: `internal/backend/mutate/adapter.go`, `internal/backend/mutate/adapter_test.go`, `internal/cli/cli.go`, `internal/cli/cli_test.go`, `docs/EXECUTION-PLAN.md`, `README.md`.

- `--verbose` / `-v` added.
- Default human plan output shows `Install`, `Remove`, `Drift`, `Blocked`; `Retained` is summarized as a count and expanded only with `--verbose` or JSON.
- Repetitive per-package inventory warnings are grouped into one summary line with count; `--verbose` and `--json` retain full warnings.
- Unavailable other backend (for example missing `/opt/malt`) hidden unless `--verbose`; populated available backend still reported.
- macOS 27 bottle tag `arm64_golden_gate` added; unknown macOS version error says frmnt's bottle map needs updating and explains `--allow-source` as explicit source-build opt-in.
- Regression tests cover golden-gate bottle preflight, unknown-version text, verbose vs concise rendering, warning grouping and hidden unavailable backend.

### 4. Project Brewfile for frmnt

Files: `Brewfile` (repository root), `internal/cli/operations.go`.

- Added root `Brewfile` declaring `brew 'go@1.26'`.
- Registered with `frmnt project add .`; `frmnt --project apply` installed `go@1.26` into the selected Homebrew store (Go 1.26.12).
- `renderResult` now reports the project manifest path for `--project` operations instead of always the global Brewfile.

### 5. System store vs project/temporary store separation (current work)

Problem addressed: registered project Brewfiles were previously included in every system-store desired-state view. That made project tools part of system managed state even though they were absent from the main Brewfile, and because Homebrew was the only physical store, project tools were installed system-wide.

Config (`internal/config/config.go`, `docs/config.example.yml`):

- New YAML key `project_store` with values:
  - `ephemeral` (default, also empty value): project tools are temporary in the system store for the duration of `run`/`shell`, then removed if newly installed.
  - `malt` or `brew`: use that separate configured backend/prefix as the dedicated project/temporary store. Validation requires it to differ from the system `backend`; values are strict.
- `project_store` is included in the strict config schema so unknown types/values fail validation; `SaveBackend` preserves it.

Reconcile engine (`internal/reconcile/engine.go`):

- `Engine.IsolatedProjectStore` marks an engine operating on a dedicated project store. It trusts alternate manifests after the CLI resolves a registered project path, and its desired state contains only the selected project manifest (not the system Brewfile).
- System engine `desired()` no longer loops over `state.Data.Projects`: registered project manifests never silently become system desired roots, so they cannot mask system drift or claim system ownership. A registered alternate manifest explicitly targeted in the system store still combines with the global Brewfile for preview safety, but unrelated projects are ignored.
- `Request.Clear` added for explicit store emptying (`gc --projects`): ignores desired manifests and builds a plan to remove all installed enabled unprotected packages in that store, respecting active leases/claims/exemptions and pins. It works even when the project-store manifest file is absent.
- `prepare()` allows a missing manifest when `Clear` is set and does not edit manifests for clear requests.
- `Run()` skips the registered-alternate check only for `IsolatedProjectStore` engines; system store still rejects unregistered `--file` mutations.

CLI (`internal/cli/project_store.go`, `internal/cli/operations.go`, `internal/cli/cli.go`):

- `projectStoreConfig` / `makeProjectEngine` build a dedicated engine from the configured project backend and use a separate `project-store.Brewfile` path so the system Brewfile is not mixed into project store reconciliation.
- `--project` on mutating system commands:
  - In separate-store mode routes to the project engine; `apply`/`install` run as project-scoped reconciliation so other project packages are not removed.
  - In ephemeral mode returns an actionable error directing users to `frmnt run`/`shell` or setting `project_store: malt|brew`.
- `frmnt run` / `frmnt shell`:
  - Looks up the project in the system registry, loads its Brewfile and resolves formula roots.
  - Separate store mode: reconciles and leases inside the dedicated project store; packages remain there until removed or `gc --projects`.
  - Ephemeral mode: creates a temporary execution request for the project roots in the system store (`--skip-link` for new roots), leases them, resolves the executable from the resulting snapshot, and on clean noninteractive exit releases the lease and removes only packages that were newly added during that session (`addedPackageIDs`). Pre-existing system packages are reused and not removed. Interactive/uncertain exits retain the lease as before.
- Non-project `frmnt exec`/`x` without `--keep` routes to the dedicated project store when configured; `--keep` remains a system-store promotion path. Default cached exec behavior keeps its 7-day claims in whichever store it targets.
- `frmnt gc --projects [--dry-run] [--yes]`:
  - Separate store: previews/executes `Engine.Run(Request{Kind:"gc", Clear:true, Prune:true})`, removing all unprotected packages from the dedicated project store with confirmation prompts or `--yes`, respecting active leases.
  - Ephemeral mode: exits with a clear guidance error explaining project tools are ephemeral and `frmnt gc` collects legacy managed system packages.
- `frmnt project remove` no longer implicitly runs system GC; stale project registry handling remains.
- `--projects` is rejected on commands other than gc/cleanup/autoremove.

Tests added:

- `internal/config/config_test.go` — `TestProjectStoreConfig` defaults, allowed malt, rejects same-backend/unknown.
- `internal/reconcile/engine_test.go` — `TestSystemScopeIgnoresRegisteredProjectRoots`, `TestIsolatedProjectStoreIgnoresSystemManifest`, `TestClearStoreRemovesAllInstalled`.
- `internal/cli/cli_test.go` — `TestProjectStoreSelectionAndAddedIDs`, `TestGCProjectsEphemeralIsActionable`.

Migration note for this Mac:

- `go@1.26` was installed into the system Homebrew store by the earlier `--project apply`. Under the new system-scope rules it is a managed package with no system declaration and appears as an explicit `Remove` candidate in `frmnt plan` (`managed package no longer desired`), not as a system desired package. Running `frmnt gc` (or `frmnt uninstall go@1.26`) removes that legacy system-store package; subsequent `frmnt run -- go ...` uses ephemeral/no-link semantics by default (or the configured dedicated project store).
- A physically separate store requires a second backend installation. On this Mac Homebrew is the only available backend; Malt is configured as an optional second backend but its executable `/opt/homebrew/bin/malt` and `/opt/malt` prefix are currently absent. `project_store: ephemeral` works with the single Homebrew store; `project_store: malt` will become active once that backend is installed/configured.

### Verification performed

- `go test -count=1 -mod=readonly ./...` — all packages pass (including new tests).
- `go vet -mod=readonly ./...` — passes.
- Built `bin/frmnt` (`0.1.1-dev`) with the project-local Go 1.26.8 toolchain.
- Read-only smoke on the Mac after the project-store change: `frmnt --dry-run plan` lists only `Remove formula go@1.26 — managed package no longer desired` for the legacy project-installed package; system Brewfile entries remain retained; no project declaration leaks into system desired state.

### Constraints and limitations

- Mutating behavior was verified with fake/fixture backends only. No additional real package mutations were performed during this change; the pre-existing real `go@1.26` cleanup was left as the explicit `frmnt gc` action described above.
- `project_store: ephemeral` still physically uses the shared selected native store while the command runs; `--skip-link` reduces linking but cannot guarantee transitive dependencies stay off global PATH. It prevents persistence and cleans newly added packages after proven completion.
- Interactive shells and detached/background children remain conservatively leased and are not auto-cleaned; release with `frmnt leases release TOKEN --yes` after confirming inactivity.
- Dedicated project store mode currently supports the existing `malt`/`brew` backend configurations; there is no third package store implementation or custom second-Homebrew-prefix installer.
