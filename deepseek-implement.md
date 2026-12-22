# DeepSeek implementation log

Branch: `deepseek-code` (branched from `main` at `81dd676`).

This file tracks every implementation change made on this branch so the work can be reviewed and continued without reading the full chat transcript.

## Commits on this branch

- `d8656f9` — Add package adoption, provider picker, and concise diagnostics.
- `678847f` — Hide unavailable other backend unless verbose.
- `1423825` — Add frmnt project Brewfile and report project manifest in results.
- `a9b76a3` — Separate project tools from the system store with ephemeral or dedicated project store, plus `gc --projects`.
- `0c3349f` — Add terminal colors, clearer status formatting, and live install progress bar with last native output line.
- `cfe8359` — Mark retained leases so they are not auto-reaped after uncertain executions, and name the interactive TTY retention reason.
- `e87b296` — Reap stale execution leases and scope lease conflicts to protected package changes.

- `461706f` — Add dedicated frmnt store for projects, exec, and disposable non-system packages, with `frmnt gc` always clearing it.

- `2cf7c4e` — Prevent and repair accidental Homebrew clones in the frmnt store and use source Homebrew metadata for provider discovery.

- `f7e4611` — Expand test coverage for frmnt store, gc clearing, clone repair, styling/progress, lease reaping, and streaming; fix symlink check order and serialize stream callbacks.
- `091d3bf` — Fix review findings for store safety, leases, adoption, routing, and output.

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


### 6. Terminal coloring, formatting, and live mutation progress

Files: `internal/cli/style.go`, `internal/cli/progress.go`, `internal/cli/progress_test.go`, `internal/cli/cli.go`, `internal/cli/operations.go`, `internal/cli/adopt.go`, `internal/cli/cli_test.go`, `internal/progress/progress.go`, `internal/command/runner.go`, `internal/command/runner_test.go`, `internal/backend/mutate/adapter.go`, `internal/backend/mutate/adapter_test.go`, `internal/reconcile/engine.go`, `README.md`, `docs/EXECUTION-PLAN.md`.

Formatting/color:

- `styleSet` (`internal/cli/style.go`) applies ANSI emphasis only for interactive terminals; disabled by `NO_COLOR` or `TERM=dumb`, enabled by `FORCE_COLOR`/`CLICOLOR_FORCE` or TTY detection. Redirected output, tests and `--json` stay plain.
- `frmnt status`/`plan` now leads with a bold green `✓ All in sync` when the plan has no pending actions and inventory is verified; otherwise a highlighted `! Out of sync` / `✗ Attention needed` headline with counts, `! Brewfile missing`, or `! Inventory unverified`. Details are indented below; `Install`/`Remove`/`Drift`/`Blocked` groups are color-coded with markers and counts; `Retained` remains summarized unless verbose.
- Package names are bold, kinds and paths accented, verified state green/red, warnings amber, errors red. Styled outputs cover status/plan/result, help/version, adopt, init, project, history, leases, shim, query list/info, bundle check/list, upgrade/update/cache, confirmation prompts and action confirmations.
- Warnings are emitted after the main human report so the highlighted headline is the first thing on a terminal; grouped warning text and `--verbose` behavior are unchanged.
- Native-compatible path output, raw `brew`/`malt` search/version passthrough, and JSON remain unstyled.

Live install progress:

- New lightweight `internal/progress` package carries transient events (`Action`, package `ID`, `Index`/`Total`, `Line`, `Done`) through `context.Context`; no required method was added to the stable `model.Runner` interface.
- `command.ExecRunner` adds optional `RunStream(ctx, spec, onLine)` which splits stdout/stderr lines on `\n` and `\r`, forwards non-empty lines, flushes a trailing partial line, and still returns the complete buffered stdout/stderr and same cancellation/error behavior as `Run`.
- `mutate.Adapter` uses `RunStream` when the runner implements it and a progress observer is active, but only for mutation verbs (`install`, `uninstall`, `upgrade`, `update`, `reinstall`, `cleanup`, `purge`, `zap`, `link`, `unlink`) so metadata/trust JSON does not flash.
- Reconcile engine emits indexed `Installing`/`Removing`/`Linking` events around package mutations; CLI `upgrade`, `update`, and `cache` emit their own events.
- `internal/cli/progress.go` renders a transient three-line status panel to stderr on a TTY: `[i/N] Installing formula name`, an animated Unicode bar with percentage tied to package progress, and `↳ <latest clean native output line>`. Output lines are ANSI-stripped/control-cleaned, truncated to terminal width, and the panel is cleared (and cursor restored) before final results/errors. Non-TTY/JSON/dry-run/`TERM=dumb` paths emit no control sequences.

Tests added:

- `internal/command/runner_test.go` — `TestExecRunnerStreamsLines` verifies newline/carriage-return/partial-line streaming with full buffered result preserved.
- `internal/backend/mutate/adapter_test.go` — `TestAdapterStreamsMutationOutputIntoCtxObserver`.
- `internal/cli/cli_test.go` — `TestRenderSyncedHeadlineAndColor`, `TestRenderPlainOutputHasNoANSI`, `TestProgressFrameShowsBarAndLastLine`.
- `internal/cli/progress_test.go` — `TestProgressDisplayDrawsAndClears` verifies header, bar, last line, clear escape sequence and cursor restore.


### 7. Stale lease reaping and scoped lease conflicts

Files: `internal/cli/lease.go`, `internal/cli/operations.go`, `internal/cli/cli.go`, `internal/cli/lease_test.go`, `internal/reconcile/engine.go`, `internal/reconcile/operations.go`, `internal/reconcile/adopt.go`, `internal/reconcile/engine_test.go`, `README.md`, `docs/EXECUTION-PLAN.md`.

Problem addressed: `frmnt x cowsay -- hello` failed with `active execution lease ... prevents package changes` because leases retained from earlier interactive/uncertain sessions had dead owner PIDs and were never reaped automatically; additionally every lease blocked all package changes, including unrelated installs.

- Added `Engine.LeaseActive func(context.Context, state.Lease) (bool, error)`; nil conservatively treats leases as active. CLI wires it to `App.leaseActive`, which runs `/bin/ps -p PID -o lstart=` and compares the recorded `ProcessStart`. If `ps` cannot match and `syscall.Kill(pid, 0)` confirms `ESRCH`, the lease is stale; any unknown observation stays active.
- `Engine.withStateDb` / `WithState` and `Engine.Run` / `Adopt` prune stale leases before loading state; `Preview` filters them without writing. `Engine.Release` deliberately skips pruning so explicit `frmnt leases release TOKEN --yes` still succeeds on a stale token.
- Active leases no longer block all package changes. `leasePlanConflicts` computes the leased package closure and blocks only when the plan installs, removes, or promotes a package in that closure; unrelated installs and cleanup proceed. `gc --projects`/clear plans retain leased closures and remove other packages. Conflict errors now name the protected package and lease token plus release guidance.
- `frmnt leases` labels each lease `active`, `stale`, or `unknown` using the process check (read-only; no pruning).
- Live local state cleanup: the four stale leases present on this Mac (PIDs 72786, 73448, 76578, 78068, all confirmed dead) were released with `frmnt leases release TOKEN --yes`; `frmnt leases` now reports `No active execution leases` and `frmnt --dry-run x cowsay -- hello` previews an install without a lease error.

Tests added:

- `internal/cli/lease_test.go` — `TestLeaseActiveUsesProcessStartIdentity` matches start timestamp, treats reused PID as stale, and missing output as stale.
- `internal/reconcile/engine_test.go` — `TestStaleLeaseIsPrunedAutomatically`, `TestActiveLeaseAllowsUnrelatedInstall`, `TestActiveLeaseBlocksOverlappingPromotion`, `TestPreviewIgnoresStaleLease`, `TestActiveLeaseRetainsClearedStorePackages`.


### 8. Retained lease marker and explicit interactive warning

Problem addressed: interactive TTY executions are deliberately treated as uncertain because the child shares the terminal foreground group and can leave background descendants. The previous stale-lease reaping checked the frmnt process PID, so an intentionally retained lease became `stale` and was auto-reaped after frmnt exited, undermining that protection.

- Added `Lease.Retained bool` (`json:",omitempty"`) in `internal/state/state.go`; old records without it remain valid. `Engine.RetainLease` sets it.
- `Engine.leaseIsActive` and CLI `leaseActive` always treat `Retained` leases as active/null-stale; stale reaping never removes them. Explicit `frmnt leases release TOKEN --yes` still removes them because `Release` skips pruning and matches the token.
- `execute` marks the lease retained with a background-timeout context before printing retained warnings for RunTracked error, exit >=128, and uncertain execution. Interactive TTY uncertain warnings now say `Interactive terminal execution; background descendants cannot be ruled out; lease retained:`. Noninteractive background uncertainty keeps the existing message.
- `frmnt leases` labels retained leases `retained` instead of `stale`/`active`.
- Current local lease `d3b19a1932b6998c624f90df996ba0f8` predates the marker and remains `stale`; it will be reaped or can be released explicitly.

Tests added:

- `internal/cli/lease_test.go` — `TestLeaseActiveTreatsRetainedAsActive`.
- `internal/reconcile/engine_test.go` — `TestRetainedLeaseSurvivesStaleProcessIdentity` verifies retained lease survives stale process callback and retains cleared-store packages.


### 9. Dedicated frmnt store for projects, exec, and non-system packages

Files: `internal/config/config.go`, `internal/config/config_test.go`, `internal/cli/store.go`, `internal/cli/project_store.go`, `internal/cli/cli.go`, `internal/cli/operations.go`, `internal/cli/cli_test.go`, `internal/plan/plan.go`, `internal/plan/plan_test.go`, `internal/reconcile/engine.go`, `internal/reconcile/engine_test.go`, `README.md`, `docs/EXECUTION-PLAN.md`, `docs/config.example.yml`.

- `project_store` now defaults to `frmnt` (legacy `ephemeral`, `brew`, `malt` still accepted). New `paths.store` config path defaults to `<paths.data>/store`; config validates it as an absolute distinct path.
- The frmnt store is a dedicated Homebrew-based store prefix. `ensureFrmntStore` copies the configured source `bin/brew` script privately into `<store>/bin/brew` (so Homebrew resolves prefix/cellar to the store) and links `<store>/Library/Homebrew` to the source Homebrew library, with a separate empty `Library/Taps`. `frmnt store init|status` exposes it; project/exec operations auto-initialize it. Store engine uses Homebrew backend with `Brew.Prefix = paths.store`, `Brew.Executable = store/bin/brew`, `Paths.Brewfile = <data>/project-store.Brewfile`, native-only management kinds, and shared state DB with a distinct scope.
- `frmnt run`/`shell`, `--project apply/install`, and non-`--keep` `exec`/`x` route to the frmnt store; system Homebrew/Brewfile remain untouched. `--keep` still targets/promotes into the system store. `--project status/plan` targets the store too.
- `plan.Clear` builds a clear plan for all installed core packages, ignoring desired state, ownership, claims, pins, enabled-kind flags and retained leases; it orders removals using known dependency edges and falls back to deterministic order for cycles/unknown edges. `Engine.viewPlan` `Request.Clear` protects only active non-retained execution lease closures. After clearing protected packages, engine removes claims/leases referencing packages no longer installed.
- `frmnt gc` (and cleanup/autoremove) always clears the dedicated project store in addition to system managed orphan collection; `frmnt gc --projects` clears only the frmnt store. `gc --dry-run` previews both system and frmnt store plans. Store clear honors confirmation/`--yes` and displays as `frmnt store` with `✓ frmnt store empty` when done. `gc --cache` also clears the frmnt store before cache cleanup.
- `frmnt project`/system operations no longer expose `malt|brew` store messages for default path; existing ephemeral error guidance updated to mention `project_store: frmnt`.
- Local setup: `~/.config/frmnt/config.yml` now includes `project_store: frmnt`; `frmnt store init` initialized `~/.local/share/frmnt/store` (bin/brew copy + Library symlink). Store is empty until project/exec/gc use.

Tests added:

- `internal/config/config_test.go` — default `project_store == frmnt`, paths.store derivation/override, store distinct path validation.
- `internal/plan/plan_test.go` — `TestClearRemovesEverythingIgnoringPins` including active-protected closure.
- `internal/reconcile/engine_test.go` — updated retained-lease clear expectation (`TestRetainedLeaseDoesNotBlockStoreClear`), `TestClearIgnoresClaimsAndPins`.
- `internal/cli/cli_test.go` — updated default selection test, `TestEnsureFrmntStoreBootstrap`, `TestStoreInitCommand`, ephemeral config fixture.


### 10. frmnt store accidental Homebrew clone repair and prevention

Files: `internal/cli/store.go`, `internal/cli/project_store.go`, `internal/cli/operations.go`, `internal/cli/cli_test.go`, `internal/config/config.go`, `README.md`, `docs/EXECUTION-PLAN.md`.

Problem: `frmnt x cowsay` (and other store operations that trigger Homebrew's `brew which-formula` on a cold executables cache) caused Homebrew's `executables.sh` to call `brew update --auto-update`, which ignores `HOMEBREW_NO_AUTO_UPDATE` and cloned the whole Homebrew repository into the frmnt store prefix. That replaced the `Library/Homebrew` symlink with a full checkout directory and made `frmnt store init`/`shell` fail with `frmnt store library path exists and is not a symlink`.

Changes:

- `providerCandidates` now uses the configured source Homebrew executable (`cfg.StoreSourceBrewExecutable`) for read-only `which-formula` metadata when the engine targets the derived frmnt store, so no update/clone is triggered inside the store.
- `projectStoreConfig` records the source `brew.executable` in `Config.StoreSourceBrewExecutable` (in-memory only, `yaml:"-"`) before replacing `Brew.Executable` with the store entrypoint.
- `upgrade` treats `frmnt update` as a no-op (`frmnt store shares source Homebrew metadata; nothing to update`) instead of running `brew update` in the store.
- `ensureFrmntStore` detects an accidental Homebrew clone (non-symlink `Library/Homebrew` plus store `.git` with origin `github.com/Homebrew/brew`), removes `.git` and clone checkout artifacts while preserving `bin`, `Cellar`, `opt`, `var`, etc., restores `Library/Homebrew` as a symlink to the source Homebrew library, and ensures `Library/Taps` exists.
- Local repair: ran `frmnt store init` on this Mac, which removed the accidental clone metadata and restored `~/.local/share/frmnt/store/Library/Homebrew -> /opt/homebrew/Library/Homebrew`; cleaned remaining clone docs/files; `store status` reports ready with the existing store package retained.

Tests added:

- `internal/cli/cli_test.go` — `TestEnsureFrmntStoreRepairsAccidentalHomebrewClone` verifies clone layout repair, `.git`/docs cleanup, preserved Cellar package, and symlink restoration.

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

### 11. Test coverage update for all recent implementations

Added/expanded tests across the recent work:

- `internal/cli/store_test.go` — fake Homebrew runner/store fixture covering:
  - `store status --json` before and after init, `store init --dry-run`, idempotent `store init`, invalid store subcommand;
  - store bootstrap errors (missing source brew, same prefix, foreign non-symlink library dir, wrong library symlink target, symlinked store brew entrypoint, missing source Homebrew library);
  - `projectStoreConfig` frmnt store source metadata and native-only management kinds;
  - provider discovery using source Homebrew executable instead of store `which-formula`;
  - `--project apply --dry-run`, `run --dry-run`, and `shell --dry-run` routing to the frmnt store;
  - `frmnt gc` dry-run, declined confirmation, `--yes` clearing the frmnt store, source store untouched, and `gc --projects`.
  - `ensureFrmntStore` now rejects a symlinked `bin/brew` before equal-content shortcut (found by test).
- `internal/cli/style_test.go` — color env rules (`NO_COLOR`, `TERM=dumb`, `FORCE_COLOR`, `CLICOLOR_FORCE`, non-TTY), style helpers/status colors, help/version formatting plain and colored.
- `internal/cli/progress_test.go` — cursor hide/restore and clear sequences, line-before-action header, done frame, narrow widths and truncation, line cleaning/length cap, pulse bounds, disabled progress for JSON/dry-run/non-TTY.
- `internal/cli/lease_test.go` — conservative incomplete/nil-runner leases, `ps` failure fallback to `kill(0)` for live/dead PIDs, cancelled context conservatism, retained marker handling.
- `internal/config/config_test.go`, `backend_test.go` — frmnt store default, explicit frmnt, invalid store paths/types, store/state distinctness, SaveBackend preserving `project_store` and `paths.store`.
- `internal/plan/plan_test.go` — clear ordering across dependencies/cycles/unsupported kinds, active protection closure, duplicate/invalid clear inputs.
- `internal/reconcile/engine_test.go` — clear with missing manifest, dangling claims/leases pruning after clear, erroring lease checks conservatively active, active lease defers overlapping removal; updated retained-lease clear tests.
- `internal/state/state_test.go` — `Retained` lease persistence and backward-compatible legacy payload without the field.
- `internal/command/runner_test.go` — concurrent stdout/stderr line streaming and trailing-line flush; `ExecRunner` now serializes callbacks with a mutex (found missing-line race in test).
- `internal/backend/mutate/adapter_test.go` — streamable command verb allowlist and mutation-only streaming behavior.

Verification:

- `go test -count=1 -mod=readonly ./...` — all packages pass.
- `go vet -mod=readonly ./...` — passes.
- `go test -race -count=1 -mod=readonly ./internal/command ./internal/cli ./internal/plan ./internal/reconcile ./internal/state ./internal/config ./internal/backend/mutate` — passes.

### 12. Review fixes for store safety, lease protection, adoption, and output

Addressed the valid issues from the external review of `60b17b6`:

- **Store ownership and physical boundaries** (`internal/cli/store.go`): added an ownership marker (`.frmnt-store`, regular file, fixed content), physical path resolution of existing ancestors, overlap rejection with source/native prefixes, symlink-root rejection, and real-directory checks for owned subpaths. Explicit `store init` can adopt an empty or recognized frmnt store layout and repair accidental Homebrew clones; automatic mutation use only provisions an absent store and rejects unowned/damaged stores. Clone repair now removes only checkout-owned `.git` and `Library/Homebrew` paths and preserves unrelated files (updated existing clone test accordingly). Store init/use holds `store.lock`; status verifies source/library/brew-entrypoint identity.
- **Read-only previews never initialize/repair the store** (`internal/cli/project_store.go`, `internal/reconcile/engine.go`, `internal/cli/store.go`): project engine construction no longer calls `ensureFrmntStore`; `Engine.Prepare` runs only for mutations (`Run`/`WithState`). An absent store is represented by an explicit empty verified snapshot with a warning for previews; a damaged/unowned store reports its condition. `store status` always observes the frmnt store via `frmntStoreConfig` independently of configured routing mode.
- **Retained and legacy leases protect packages** (`internal/state/state.go`, `internal/reconcile/operations.go`, `internal/reconcile/engine.go`): leases record `FormatVersion` (1 for current leases); missing/legacy version and retained leases are conservatively active/protected until explicit release. Execution uses atomic `ReserveRetained`; `gc`/Clear protects all active/retained/legacy lease closures and no longer prunes active reservations; claims for removed packages are still cleaned. Store clearing leaves leased/retained packages and their leases intact.
- **Reservation and clear-plan correctness** (`internal/plan/plan.go`, `internal/plan/plan_test.go`): `Clear` follows source-tap edges in protected closures, blocks removals when protected/candidate dependency metadata is incomplete or inventory unverified, and refuses to remove casks (retained with explicit reason). Added interleaving test Reserve → Clear empty store → Install → ExtendLease.
- **Disposable-store isolation** (`internal/cli/project_store.go`, `internal/reconcile/engine.go`, `internal/backend/mutate/adapter.go`, `internal/cli/operations.go`): frmnt store rejects cask declarations and service-bearing manifests/commands; legacy store casks are retained rather than cleared. Derived frmnt Homebrew commands set store-private `XDG_CONFIG_HOME` (and clear `HOMEBREW_XDG_CONFIG_HOME`) so trust/services user config does not alter the source Homebrew. `RemoveStore` uses `uninstall --formula --force` only for the disposable store to handle pins and multiple versions; legacy alternate project stores now collect only scoped managed packages instead of clearing the native prefix.
- **Read-only provider discovery** (`internal/cli/operations.go`): reads Homebrew's `--cache` path and `api/internal/executables.txt` directly, matching executable entries; never calls `which-formula`/`update`. Missing/stale cache fails with explicit `--formulae`/metadata-refresh guidance. `resolveNativeID` uses source Homebrew metadata for the derived store.
- **Adoption and config correctness** (`internal/cli/adopt.go`, `internal/reconcile/adopt.go`, `internal/config/backend.go`, `internal/config/config.go`): absent configured backend (both prefix and executable absent) triggers alternate-backend probing only on auto-selection; partial/corrupt/unverified installations fail conservatively; unsupported scope flags rejected. Adoption preview filters stale leases identically to execution; adoption revalidates unchanged manifest bytes/identity and project input manifests before publishing ownership; `SaveBackend` validates the complete resulting config via shared `parseConfig` before writing, exposes `CheckBackendSave`, and adoption prevalidates backend persistence. Derived legacy `brew`/`malt` project configs are marked in-memory (`DerivedProjectStore`) so they validate for mutation while persisted conflicting configs are rejected.
- **Project migration protection** (`internal/reconcile/engine.go`): system planning protects registered project roots and last-known roots from missing project manifests instead of making prior project installations system orphans; updated local project-scope test to assert protection/retention.
- **Lease dependency conflicts** (`internal/reconcile/engine.go`, `internal/cli/cli.go`): `Engine.Dependencies` reads Homebrew dependency metadata; installs under active/retained leases require complete dependency sets and conflict against leased closures, conservatively blocking unknown metadata.
- **Project routing and legacy ephemeral options** (`internal/cli/operations.go`, `internal/reconcile/engine.go`): bundle aliases clear the resolved project flag before recursive dispatch; project gc runs one scoped project-store operation; project upgrade uses the resolved `--file` manifest. Ephemeral project execution carries `TemporaryEntries` (declarative options) and prerequisite taps into the temporary request without editing the system Brewfile.
- **Leases UX** (`internal/cli/operations.go`, `internal/cli/lease.go`): listing gathers system and project-store scopes with explicit labels and JSON scope fields; release resolves the token in its actual scope and refuses release while process identity is running or uncertain (with unknown metadata conservatively blocking).
- **GC JSON and output** (`internal/cli/operations.go`, `internal/cli/store.go`, `internal/cli/cli.go`): `gc`/`cleanup`/`autoremove --json` emit one strict `gcJSONReport` with `system`, `store`, optional `cache`, and `errors`; `cache` refactored to `runCache` for reuse. Frmnt-store headlines use verified package counts and no longer claim `empty` when retained packages exist.
- **Progress and tests** (`internal/cli/progress.go`, `internal/cli/operations.go`, `internal/cli/cli_test.go`): progress stops before success/error/prompt output and before nested cache prompts; mid-progress completion is indexed against total; narrow widths use compact rendering without inflating to 20 columns; terminal width accepts any positive width. Color render test now controls `TERM` explicitly (fixing `TERM=dumb` runs).

Tests added/updated:
- `internal/plan/plan_test.go` — source-tap protection, incomplete dependency blocking, cask retention.
- `internal/reconcile/engine_test.go` — reservation interleaving, legacy lease protection, retained-lease clear protection, disposable store cask/service rejection, unknown dependency metadata/leased dependency blocking, project-root protection.
- `internal/reconcile/adopt_test.go` — same-inode manifest edit revalidation, stale-lease preview/actual parity.
- `internal/cli/store_test.go` — preview non-initialization, routing-independent store status, symlink/ancestor/foreign store safety, explicit repair requirement, strict GC JSON, cross-scope lease listing/release, project bundle/gc/upgrade routing, missing provider metadata no update.
- `internal/cli/cli_test.go` — adopt unsupported flags, backend absence classification, TERM-controlled color test; `internal/cli/progress_test.go` — narrow widths and mid-progress percentage.
- `internal/cli/store_test.go` fake runner updated for `--cache` metadata and `deps`.
- `internal/backend/mutate/adapter_test.go` — private Homebrew config env and forced store removal.
- `internal/config/config_test.go` — SaveBackend complete validation/conflicting legacy config unchanged.

Verification: full `go test -count=1 -mod=readonly ./...`, `go vet -mod=readonly ./...`, race tests on affected packages, and `gofmt` clean.


### 13. Interactive package browser (`frmnt browse`)

Files: `internal/tui/packages.go`, `internal/tui/packages_test.go`, `internal/cli/browse.go`, `internal/cli/browse_test.go`, `internal/cli/operations.go`, `internal/cli/cli.go`, `README.md`, `docs/EXECUTION-PLAN.md`.

- Added a Bubble Tea v2 package browser model in `internal/tui`:
  - shows installed packages immediately with fuzzy filtering; a non-empty query triggers debounced read-only native search results merged with installed packages and deduplicated by typed ID;
  - formula and cask search results are typed separately; taps and extension kinds stay locally filterable but are not remotely searched;
  - Space toggles pending install (available package) or uninstall (installed package), Tab cycles kind filter (all/formulae/casks/taps), ↑/↓/Home/End move, Backspace/Ctrl+U edit/clear query, Enter returns the immutable selection, Esc/Ctrl+C cancel;
  - pending selections survive new searches and are summarized in the footer; stale search responses are ignored by sequence/generation; search errors and unverified inventory are displayed in the UI;
  - narrow terminals are width-clipped consistent with the other TUI models; no manifest or native mutation occurs from navigation/search.
- Added `frmnt browse [QUERY]` plus terminal fallbacks:
  - `frmnt search` without a query opens the browser (with one query, existing raw native search remains unchanged);
  - bare `frmnt install` / `uninstall` / `remove` / `rm` opens the browser only on an interactive terminal; noninteractive invocations keep existing errors;
  - `--json` and noninteractive `browse` fail with actionable messages; unsupported flags/arguments are rejected; `browse` is treated as a project mutation so ephemeral project stores reject it instead of touching system packages.
- Added CLI search adapter in `internal/cli/browse.go`:
  - queries native `search QUERY --formula` / `--cask` per enabled kind; treats native no-match stderr/stdout responses as empty results while surfacing actual search failures and not mutating metadata;
  - uses the configured source Homebrew executable for derived frmnt-store metadata;
  - parses one package per line, ignores headers/warnings/error lines/invalid names, preserves canonical typed identities, and deduplicates.
- Added selection application:
  - installs selected packages using the normal `install` path (or `project` path in an isolated project store), then uninstalls selected packages using the normal `uninstall` path;
  - `--dry-run` previews each selected operation without writing; failed installs stop before removals; progress/result rendering reuses existing CLI paths.
- Updated help (`browse [QUERY]`), README command docs/section, and execution plan amendment.

Tests added:
- `internal/tui/packages_test.go` — local filtering/toggle/cancel, remote search tick/result/dedup/stale-response handling, pending persistence and ordering, kind filter/search kind propagation, search error and unverified notice, narrow width rendering, Init scheduling/empty selection, remote installed normalization.
- `internal/cli/browse_test.go` — native search parsing and kind/source routing, disabled kinds and extension/tap skip, search error propagation, installed-choice filtering, install-then-uninstall application, dry-run non-mutation, failed install skipping removal, noninteractive/JSON/unsupported-flag rejections.
