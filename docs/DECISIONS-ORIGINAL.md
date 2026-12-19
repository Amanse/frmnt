# Declarative Homebrew — Rust wrapper design

Draft for review · December 19, 2026

## Review instructions

Every numbered decision below already contains my recommended answer. Edit any answer you want changed. Everything you leave as written is the proposed specification. You can also add notes anywhere in this file.

The project would provide a native Rust executable that can act as `brew`, use a standard Brewfile as the authoritative declaration of permanent packages, and delegate package installation to the actual Homebrew executable. This document is a design proposal. It does not change the current Brewfile, shell, Homebrew installation, or package policy.

## 1. Decisions for you

### Product and scope

| # | Question | Recommended answer (editable) |
|---|---|---|
| D01 | What should the project and executable be called? | Working name `declarative-brew`, with standalone binary `dbrew` and optional `brew` shim. Pick a public name later. | Yeast or frmnt (Ferment), check if yeast is already a program
| D02 | Should it replace the normal `brew` command? | Yes, through an optional PATH shim. Develop and test with `dbrew` first. Both entry points share the same implementation. | Optional shim, also an arg to install that shim correctly 
| D03 | Which platforms should v1 support? | Apple Silicon macOS first, using the existing Homebrew prefix. Keep architecture and prefix detection portable for Intel macOS. Linux support later. | Only apple silicon macos
| D04 | Where is the permanent manifest? | `~/Brewfile` by default, with explicit configuration override. Preserve its Stow symlink and underlying Git-tracked file. | ~/.local/share/frmnt or ~/.local/share/yeast
| D05 | Which package types are in scope? | Formulae, casks and taps. Leave App Store, language package managers, editor extensions and other Bundle ecosystems outside v1 management. | All packages but settings in global config, MANAGE_APP_STORE: true/false, basic yml config
| D06 | Should this manage Homebrew itself or maintain a separate package store? | Use the existing native Homebrew installation and prefix. Update Homebrew through its normal commands. | Default is separate package store, but option to change it
| D07 | Should permanent installs and removals edit the file automatically? | Yes. The default `brew install` and `brew uninstall` commands modify the selected Brewfile, then apply the intended change. | Yes
| D08 | Should an edited Brewfile apply immediately? | On `brew apply`, or after a successful `brew edit` followed by an apply prompt. No filesystem watcher or background service in v1. | On `brew-apply` no automatic daemon for checking FS
| D09 | How strict is declarative management? | After first-run adoption, apply reconciles all declared formulae, casks and taps in the managed scope. Routine install/remove reconciles the requested change and its managed dependencies. Other discovered drift is reported. | Yes reported, and an option 1) accept all installed 2) uninstall all drifted 3) editer with a TUI (space to select, fuzzy search, enter to submit)
| D10 | Should raw Homebrew commands be available? | Yes, `brew native …` explicitly invokes the real executable. A later `brew status` reveals drift. Read-only commands use native Homebrew transparently. | No

### Cleanup and upgrades

| # | Question | Recommended answer (editable) |
|---|---|---|
| D11 | Should removing a package automatically remove unused dependencies? | Yes, after successful removal and fresh dependency verification. Always preserve dependencies required by permanent declarations, projects, active executions and other retained packages. |
| D12 | Should removing a Brewfile entry uninstall the package even if another package uses it? | Remove its explicit declaration and keep the package installed as a dependency. Explain what still needs it. |
| D13 | What happens to packages installed outside the wrapper? | Report them as drift. First-run adoption offers import, retain as exempt, or remove. Later explicit `brew apply` handles undeclared roots; automatic per-package cleanup cannot silently delete unrelated drift. |
| D14 | When should confirmation be required? | Ordinary requested uninstalls and their verified orphan dependencies run automatically. Require confirmation for first adoption, unexpected drift removal, ambiguous ownership, application-data deletion, and an unexpectedly expanded destructive plan. `--yes` accepts a complete displayed plan where supported. |
| D15 | Should application data and preferences be cleaned automatically? | Use standard cask uninstall. Only explicit `brew zap <cask>` or `--zap` requests may invoke cask zap, with affected paths displayed when available. |
| D16 | Should cache cleanup run automatically? | Keep Homebrew downloads for reuse. Run targeted stale-version/cache cleanup after safe package changes, respecting active leases. `brew gc --cache` requests broader native cache cleanup. | When cache is above a certain size, install/update commands can give a warning, you should run, and above another it will prompt run gc Y/N
| D17 | Should install/apply upgrade packages automatically? | No deliberate unrelated upgrades. Use no-upgrade bundle semantics. Permit necessary dependency changes imposed by Homebrew, display them in plans when discoverable, and log actual changes. |
| D18 | What does `brew upgrade` mean? | Explicitly upgrade eligible declared packages and required dependencies. Named upgrades supported. Keep a separate `brew update` for Homebrew metadata. |
| D19 | Should source compilation happen? | Prefer bottles and vendor casks. Require explicit `--allow-source` if a compatible bottle cannot be established. Use native bottle controls where supported; disclose any native fallback that cannot be prevented. |
| D20 | Do we need exact versions or rollback? | Store observed versions for diagnostics and history. Support versioned formulae and native pinning. Restore previous manifests from history and reapply with available versions. Full lockfile or atomic binary rollback deferred. |

### Temporary tools and projects

| # | Question | Recommended answer (editable) |
|---|---|---|
| D21 | What should `brew exec` do by default? | Run a formula-provided executable, installing the required formulae as needed and caching temporary roots for 7 days from last completed use. |
| D22 | Other execution modes? | `brew exec --ephemeral …` drops its temporary claim on exit and triggers scoped cleanup. `brew exec --keep …` adds the requested roots to the global Brewfile. Existing permanent/project packages are always protected. |
| D23 | Should temporary tools appear in the permanent Brewfile? | Only for `--keep` or explicit promotion through `brew install`. Their claims otherwise live in local state. |
| D24 | How isolated should temporary commands be? | Prefer native installation with `--skip-link` for new temporary formula roots when supported. Run with selected formula paths prepended, accepting the shared Homebrew store and its limitations. Do not unlink packages that were present before execution. |
| D25 | Should exec install GUI apps? | Formulae only. Casks are permanent/project declarations unless explicitly uninstalled later. |
| D26 | What if several formulae provide the same executable? | Prefer a uniquely installed provider. If ambiguous, list candidates and require `--formulae=…` or explicit selection. Never execute a different provider merely because it occurs earlier on the ambient PATH. |
| D27 | Should project Brewfiles be supported? | Yes, in the second implementation phase. Explicit `brew project add` registers a trusted file. `brew run`, `brew shell`, or `brew apply --project` use it. |
| D28 | Which manifest does ordinary install target inside a project? | The global manifest by default, even in a project directory. Use `--project` to modify the selected local manifest. |
| D29 | What happens when a project is deleted or unregistered? | Missing/moved files retain their last known roots and appear as stale. Explicit project removal releases its claims and permits cleanup. Support relocation without losing ownership. |
| D30 | Should garbage collection run by schedule? | Run scoped GC after removals and ephemeral sessions. Expired cache entries become eligible at the next explicit apply/GC or subsequent successful mutating command. No daemon or LaunchAgent in v1. |

### Safety, compatibility and tooling

| # | Question | Recommended answer (editable) |
|---|---|---|
| D31 | How much of the Brewfile Ruby DSL do we support? | Literal formula/cask/tap declarations, comments, blank lines, multiline arguments and supported literal options. Parse Ruby syntax with a concrete syntax tree. Unsupported executable or dynamic Ruby makes that file ineligible for managed edits or cleanup until explicitly migrated. |
| D32 | Should third-party tap trust be declarative? | Yes for literal trust declarations. Respect existing global trust and show explicit trust changes. No automatic broad trust or trust-store reset on routine cleanup. |
| D33 | What if installation fails after editing the Brewfile? | Keep the requested manifest as desired state, record the partial outcome, and allow idempotent retries. Pause destructive actions when the install/verification stage fails. |
| D34 | Should the wrapper create Git commits automatically? | No. Keep local operation history and manifest snapshots. Optionally add an opt-in commit feature later. Standard Git workflows remain independent. |
| D35 | How should native commands and unsupported flags behave? | Forward known read-only commands unchanged. Translate supported mutations and aliases. For unsupported flags or native mutations, explain the limitation and offer the explicit `brew native` route. No silent bypass. |
| D36 | What about services? | Preserve declared service options. Apply services idempotently and stop services owned by a package before removing it if relevant. Report service/data risks, surface failures, and retain service data. |
| D37 | How should multiple simultaneous commands work? | Serialize all wrapper planning and package mutations with a per-prefix process lock. Protect active executable sessions with persisted leases. Do not hold the global mutation lock for the duration of a running command. |
| D38 | Where should state and logs live? | `~/.local/state/dbrew/` (respect XDG_STATE_HOME). SQLite for project registrations, temporary roots, operations and audit history. Configuration under `~/.config/dbrew/`. |
| D39 | Should this include a GUI? | Text CLI, compact diff/summary, JSON status/plan and normal Zsh completion first. A GUI can consume the same structured plans later. |
| D40 | How should this be released? | Single native release binary with pinned Rust toolchain and committed Cargo.lock. Test via standalone `dbrew` before installing the optional shim. Package-manager distribution later. |

Additional preferences or corrections:

- 

---

## 2. System architecture

```mermaid
flowchart TD
    CLI[CLI parser and native command router] --> Engine[Reconciliation engine]
    Engine --> Manifest[Manifest reader and editor]
    Engine --> Inventory[Native inventory adapter]
    Engine --> State[SQLite state and operation journal]
    Engine --> Graph[Dependency graph and protection rules]
    Manifest --> Global[Global Brewfile]
    Manifest --> Project[Registered project Brewfiles]
    Inventory --> Brew[Real Homebrew executable]
    State --> Roots[Temporary roots and execution leases]
    Graph --> Plan[Structured execution plan]
    Plan --> Tx[Locked operation executor]
    Tx --> Brew
    Tx --> State
    Tx --> Manifest
    Brew --> Prefix[Existing Homebrew prefix]
```

### Responsibilities

- **Manifest** parses an ordinary Brewfile, preserves source formatting, exposes typed declarations, and builds byte-range edits. It owns file writing and conflict detection.
- **Homebrew adapter** resolves the real executable, runs native arguments directly, gathers installed/available package metadata, and exposes supported native operations with structured errors. It owns Homebrew compatibility checks.
- **Dependency graph** models package identities, installed runtime dependencies, cask dependencies and protections. It answers retained/unused queries and explains why packages stay.
- **Planner** accepts a snapshot and user intent and produces an ordered operation plan. It has no side effects and is independently testable.
- **Executor** takes the mutation lock, revalidates the snapshot, journals actions, applies changes, verifies results and handles failure recovery.
- **State** stores temporary claims, project registry, stable identities, previously applied snapshots and history. Permanent desired state lives in the Brewfile.
- **Runner** resolves formula-provided executables, creates leases, runs child processes and handles exiting, interruption and temporary cleanup.
- **CLI** handles aliases, argument validation, previews, confirmations, stdout/stderr, JSON and exit codes. Native package resolver logic stays behind the adapter.

### Repository layout

```text
Cargo.toml
Cargo.lock
rust-toolchain.toml
src/
  main.rs
  cli.rs
  config.rs
  manifest/
    mod.rs
    parse.rs
    edit.rs
  homebrew/
    mod.rs
    commands.rs
    inventory.rs
  model.rs
  graph.rs
  planner.rs
  executor.rs
  state.rs
  runner.rs
  lock.rs
  output.rs
tests/
  fixtures/
  fake_brew/
  cli.rs
  reconciliation.rs
```

One crate initially, with a small library target for tests and a binary entry point. Use `clap` for CLI parsing, `serde`/`serde_json` for wire formats, `rusqlite` for durable local state, `tempfile` for same-directory staging and `thiserror` for domain errors. Select a mature Ruby grammar such as tree-sitter-ruby after testing real Brewfile fixtures. Use standard library process APIs and OS file locks. Use a synchronous architecture initially; native Homebrew is the expensive blocking operation. Add dependencies only once the relevant component requires them. Consider bundled SQLite for a portable release artifact and keep its dependency pin in Cargo.lock.

## 3. What is authoritative?

There are three sources of information.

| Source | Meaning |
|---|---|
| Brewfile(s) | Packages and options the user currently declares |
| Local state | Temporary intent, registered project identities, ownership history and execution leases |
| Homebrew inventory | What is actually installed and what the installed packages require |

Use a typed identity such as `PackageId { prefix_id, kind, full_name }`. Store `kind` as Formula, Cask or Tap. `full_name` includes a tap when necessary and version suffixes such as `@17`. Keep aliases and old tokens as lookup metadata. Formula and cask names can overlap. Identical formulas from different taps sharing one Cellar rack can conflict; report the conflict and defer to native Homebrew.

Track installed formula *kegs*, not merely formula names. One formula may have multiple versions installed, with different dependencies. Use installed keg receipt runtime dependencies and conservative union across retained versions. For casks, record the cask token, installed receipt, current available definition and applicable `depends_on` metadata. A changed or removed upstream definition cannot justify dropping unknown dependencies.

Desired roots are the union of:

1. Applicable global Brewfile declarations.
2. All registered projects' applicable declarations and last known roots for unavailable files.
3. Unexpired temporary execution claims and active execution leases.
4. Explicit retention exemptions and native pins/keep references.

Unmanaged or ambiguous packages act as protected roots in scoped cleanup. They receive a visible drift classification for a later full apply. `installed_on_request` is evidence for importing existing explicit packages, not the permanent source of desired state.

Observe roots and actual inventory independently. A desired package can be missing, installed correctly, outdated, unavailable, or installed under an alias. A package that is installed can be desired, transitive, temporary, exempt, drifted, or uncertain. These classifications may overlap.

### Local state and history

Suggested SQLite schema:

| Table | Contents |
|---|---|
| `prefixes` | Resolved native executable, prefix identity, architecture, detected capabilities |
| `manifests` | Global/project ID, canonical path, last parsed hash, last applied hash, stale status |
| `manifest_roots` | Last known and previously applied root sets scoped to a manifest |
| `temporary_claims` | Package ID, mode, owner session/source, expiration time and last use |
| `execution_leases` | Session UUID, protected package/keg IDs, process identity, start time, lease status |
| `managed_packages` | Successfully observed ownership/adoption provenance, prior linked state and retention exemptions |
| `operations` | Operation UUID, intent, pre-plan fingerprint, status, timestamps |
| `operation_steps` | Ordered actions, outcome, native exit status, verification state |
| `manifest_snapshots` | Previous content or snapshot references, hashes and parent operation ID |

Use foreign keys, transaction boundaries and schema migrations. Keep bounded local history with file permissions appropriate for potentially private manifests. Avoid logging shell environments or credentials, and redact sensitive native arguments. SQLite coordinates durable logical state; an OS lock coordinates external package mutations. Deleting or corrupting the database disables automated destructive reconciliation until a fresh inventory and adoption rebuild provenance. Global permanent intent remains readable from its Brewfile.

## 4. The native Homebrew boundary

### Resolve the real binary once

Currently this Mac's first `brew` on PATH is a Malt shim at `~/dotfiles/zsh/.malt-shims/brew`. Native Homebrew is `/opt/homebrew/bin/brew`. The wrapper must never resolve its backend via an unqualified `brew` invocation.

Accept `DBREW_NATIVE_BREW` or a configured absolute path. Otherwise detect known native paths using the platform. Resolve symlinks, verify executable identity and Homebrew version/prefix, and reject a path that points back to our shim. Use direct `Command` arguments and retain the user's terminal environment except for targeted Homebrew execution controls. Protect the actual prefix and the wrapper's own executable from accidental GC.

Probe native command availability and capabilities before permitting managed actions. This Mac currently has Homebrew 7.0.21-47-g0f9f4e7. Avoid tying the public CLI to that exact build. Update the adapter fixtures for supported versions and fail closed for operations with incompatible metadata or missing safety controls.

| Native primitive | Wrapper usage |
|---|---|
| `brew info --json=v2 --installed` | Main formula/cask inventory snapshot |
| `brew info --json=v2 --formula NAME` / `--cask NAME` | Canonical identity, alias migration, availability, dependency and bottle metadata |
| `brew deps`, `brew uses --installed` | Cross-check dependency relationships and native removal decisions |
| `brew tap` | Installed taps and discovery |
| `brew list --pinned` | Native pin protection |
| `brew services list --json` | Service state when available and relevant |
| `brew bundle install --file=… --no-upgrade` | Apply validated permanent declaration groups and their supported options |
| `brew install --dry-run`, `brew uninstall --dry-run` | Native preflight when supported, supplemented by our structured plan |
| `brew uninstall --formula NAME`, `--cask NAME` | Targeted removal after proving eligibility |
| `brew bundle check --no-upgrade --file=…` | Presence/compatibility check for managed manifest scopes |
| `brew missing` | Detect broken installed formula dependencies |
| `brew which-formula COMMAND` | Native executable-provider discovery |
| `brew exec --formulae=… -- COMMAND` | Compatibility reference for native provider discovery and PATH semantics; backend only if a no-install execution mode becomes available |
| `brew bundle exec --file=…` / `brew bundle sh` | Project environment setup after wrapper-managed installation, without implicit install |

Prefer structured output and successful exit codes. Treat JSON serialization changes, incomplete inventories and native command errors as failed observations. Never interpret an error or partial list as an empty machine. Do not scrape human-readable native dry-run text as the only source of removal eligibility.

For wrapper-controlled mutations, use `HOMEBREW_NO_INSTALL_CLEANUP=1` and `HOMEBREW_NO_AUTOREMOVE=1` where supported. This keeps native uninstall/cleanup from removing additional packages before the wrapper evaluates their ownership. Let Homebrew retain its own installed-dependent/linkage protection. Verify native behavior with version-specific tests.

**Important on current Homebrew:** forced Bundle cleanup also replaces the global tap trust store. The installed Homebrew source shows that native Bundle `add` can install taps and grant trust during name resolution. Therefore v1 uses a pure Rust manifest editor and narrow native package operations for cleanup. Prefer native Bundle install only with a validated frozen manifest and supported options. Treat tap trust as an explicit desired-policy operation.

## 5. Brewfile parsing and safe edits

A Brewfile is executable Ruby. Running it just to determine what's installed could execute arbitrary commands, especially when a repository is untrusted. Use a parser to validate the managed declarative subset; never use string regexes to approximate arbitrary Ruby.

Initially support these forms:

```ruby
# CLI tools
brew "ripgrep"
brew "openssl@3"
cask "firefox"
tap "example/tools"
cask "example/tools/app", trusted: true
brew "postgresql@17", restart_service: :changed
```

Define an explicit allowlist of side-effecting options after checking their native semantics. Literal options can include quoted strings, arrays, hashes, booleans and recognized symbols. Preserve comments, ordering, quote style, whitespace, line endings and multi-line entries. Treat interpolation, conditionals, loops, method calls, arbitrary `system`, hooks and unknown options as unsupported for managed evaluation. Preserve the original file and explain the exact line that prevented operation. Support platform predicates later with a reviewed semantic model.

A single current manifest with an unsupported entry must not be interpreted as having fewer roots. Do not perform GC anywhere if that unresolved file could own candidates, unless retaining an explicit validated last-known closure is sufficient and the plan proves independence.

Safe write algorithm:

1. Acquire the per-prefix lock. Resolve the configured path, following Stow's symlink to its real target. Refuse a broken symlink rather than replacing it.
2. Read original bytes, permissions, canonical target and content hash. Validate syntax and package data.
3. Prepare exact byte-range edits. Edits are additive or remove precisely selected declarations. Merge duplicates only when their options agree. Conflicting duplicate declarations block apply with source locations.
4. Validate the proposed content and expected logical delta. Stage it in the target directory, preserving mode and required metadata.
5. Recheck the symlink target, original file identity and content hash. An external edit causes a conflict and a replan using new content; avoid silently overwriting edits.
6. Persist a local backup/journal entry, then atomically rename the staged file onto the resolved **target**, preserving the Stow link. Sync file and directory for durable publication where supported.
7. Verify the resulting file and record its new hash. Invoke native Homebrew through the frozen validated view used by the plan, with relative paths interpreted from the original manifest directory if supported.

The lock coordinates our wrapper processes. Editors and raw Homebrew are independent; hash/fingerprint rechecks reduce races, and the implementation must document the remaining interval between external edits and native invocation. A file held by the wrapper cannot be assumed immune to an external edit.

## 6. Reconciliation and garbage collection

The planner computes a deterministic ordered plan from a frozen set of manifests, native inventory, local state, active leases and command intent.

```text
R = declared roots + temporary roots + protected roots
K = R + installed dependency closure of every root in R
C = installed packages absent from K
removable = C intersect command-specific eligible ownership
```

Protect known dependents transitively, runtime dependencies recorded by actual installed kegs, native pins/keep references, and any unknown edges that make a removal unsafe. Include retained unmanaged software as roots until a full apply explicitly resolves that drift. Current recipe dependencies are useful for planning future installs. Installed runtime dependencies determine what can safely disappear now.

During a routine removal, eligible ownership is limited to removed managed roots and their previously managed dependencies that have become unreachable. During full apply, eligibility expands to undeclared installed roots included in the reviewed drift plan. During ephemeral cleanup, eligibility is limited to temporary claims and their owned closure. The underlying native uninstaller must still accept every action without overrides that ignore dependents.

### Execution order

```text
Acquire lock
  -> Recover unfinished operation records
  -> Read and validate all relevant manifests and leases
  -> Collect fresh native inventory and resolve desired identities
  -> Compute and explain plan
  -> Commit requested manifest change, if any
  -> Apply installations / required service changes
  -> Refresh and verify inventory
  -> Recompute removal eligibility against fresh state
  -> Remove eligible roots/dependents before their dependencies
  -> Recheck affected graph after every destructive batch
  -> Verify requested final state, record partial/outstanding work
Release lock
```

Install missing desired packages before deleting packages that could be necessary for the replacement. If the install or graph validation fails, preserve the desired file and abort the removal phase. If a native package conflict requires replacing an existing package first, show the specific conflict and treat it as a separate explicit plan because uninstalling the old one removes the fallback.

Use reverse dependency order for removal. For cycles and unknown dependency metadata, retain the uncertain component and report the blockage. Ask Homebrew to remove explicit packages without bypassing dependents, then requery. Never implement uninstall by deleting the Cellar, Caskroom or app paths. A removed declaration that is still needed is a successful intent change, with the dependency remaining installed.

Taps are removed last and only when no retained formula, cask, explicit tap declaration, project or required trust policy references them. Do not assume tap absence is an error for native API-provided core packages. Do not recreate or reset unrelated trust entries during tap cleanup.

Before stale-version cleanup, protect every leased keg, even if its formula has a newer active version. Do not run broad native cleanup that may remove leased kegs. Respect native exclusions and run scoped cleanup on proven safe candidates. A lease-aware GC can still remove expired root formulae without pruning every download or old keg.

Use `brew status` to display drift and explanations. `brew plan --json` returns a structured plan with snapshot fingerprint, desired delta, action list, reason, source manifest, impact and blocked actions. Applying an exported plan requires revalidation. A changed destructive plan is displayed again before execution. Apply is idempotent: after successful reconciliation, a second apply performs no unnecessary install, uninstall or service restart.

## 7. Command semantics

Examples are proposed wrapper commands. They are not instructions to run them with the existing Mac setup.

| Command | Semantics |
|---|---|
| `brew install [--cask/--formula] NAME…` | Add normalized identities to global manifest. Existing temporary/dependency root becomes permanent and gets required native link/intent treatment. Apply requested additions. |
| `brew uninstall NAME…` | Remove declaration(s). If a package is still needed, explain and retain it. If undeclared, explicitly target it for removal subject to dependency and ownership checks. Remove aliases such as `remove`, `rm`. |
| `brew tap USER/REPO` / `brew untap USER/REPO` | Mutate tap declaration and reconcile tap, preserving still-required taps. |
| `brew apply [--project] [--dry-run]` | Reconcile declarations and removable drift in the selected scope, sharing protection across all scopes. |
| `brew status [--json]` | Report declared/installed state, drift, temporary roots, leases, stale projects and recovery issues. |
| `brew diff` / `brew plan [--json]` | Render reconciliation without changing manifest, packages or trust. Metadata queries may require native caches. |
| `brew edit [--project]` | Launch configured editor on manifest, detect changes and offer apply. Use editor wait support where available. |
| `brew upgrade [NAME…]` | Explicit upgrade for eligible declared roots, including required dependencies. Respect active execution protection. |
| `brew update` | Forward native metadata update under lock. |
| `brew exec [--formulae=…] [--ephemeral/--keep] -- COMMAND ARGS…` | Supervise a tool execution. Native `x` alias behaves identically. |
| `brew run [--project] -- COMMAND` / `brew shell` | Install project requirements and run a leased environment using native Bundle facilities. |
| `brew gc [--dry-run] [--cache]` | Collect eligible expired claims and managed orphan packages. Cache flag adds native stale artifact cleanup if safe. |
| `brew autoremove` | Dependency-focused GC that respects all manifests and leases. |
| `brew cleanup` | Familiar native stale-artifact semantics, performed with wrapper protections; `brew gc` is used for claim-driven removal. |
| `brew project add PATH / list / remove PATH` | Register, inspect, unregister a project. |
| `brew history` / `brew restore ID` | View previous operations and produce a manifest restore proposal. Reapply under normal reconciliation rules after selecting it. |
| `brew native …` | Deliberate escape hatch to the configured real Homebrew path. Report drift afterward. Native operations may bypass wrapper protections. |

Support native aliases and typed multi-package installs. Preserve stdout/stderr and exit status for read-only passthroughs. Expose real `brew --prefix`, `--cellar`, `--repository`, `--cache`, `--caskroom`, `--version` and other recognized queries for development tools. `brew wrapper-version` reports wrapper version separately.

Do not silently forward unknown mutating commands. Classify `bundle install/cleanup/add/remove/dump/edit/exec`, `services`, `link/unlink`, `pin/unpin`, external commands and native aliases explicitly. For v1, translate global `brew bundle` mutations where semantics agree; require explicit wrapper project usage for other files. Unsupported native features are available through `brew native`. Forward native read-only bundle commands only when their manifest scope is explicit. `brew bundle dump` can write files, so require explicit scope and prevent writing over the managed manifest unless a deliberate adoption/import operation is requested.

Flags that change desired state must be representable and recorded, or rejected with an actionable message. This covers cask arguments, versioned formulae, forced source compilation, HEAD, overwrite, `--as-dependency`, `--skip-link`, service options, custom taps and `--zap`. Initial support focuses on common flags and literal Brewfile options. Transient native flags such as verbosity need not be recorded. `--dry-run` cannot publish manifest edits, change ownership, trust or packages.

Exit semantics: native passthrough returns native status. Managed success returns 0, invalid input 2, operational/verification failure nonzero with actionable diagnostics. Executed child status and signal semantics take priority over post-execution cleanup errors, which are reported to stderr and journaled. A successful child with failed cleanup should report a distinguishable wrapper status only if an explicitly requested strict-cleanup mode is added later.

## 8. `brew exec` internally

Native `brew exec` already installs missing formulae and prepends their paths, then replaces itself with the requested command. The wrapper must do ownership registration and supervise the native child so cleanup can happen after exit.

Example: `brew exec --formulae=jq,yq -- ./script.sh`

1. Resolve explicit formula identities or provider candidates using native metadata. For bare commands choose a unique installed provider or present ambiguity. A command path or script requires the explicit formulae list.
2. Acquire mutation lock, read inventory and claims. Register a pending execution and requested roots before installing anything. Record old installed state and claim provenance.
3. Preflight source builds, dependency/upgrade conflicts and lease compatibility. Install missing formulae using the real Homebrew. Prefer `--skip-link` for newly temporary root formulae where supported. Never change an existing package's linked or install-reason state solely because it is executed. Track dependencies newly installed by the operation, and verify the actual resulting closure.
4. Publish durable lease with selected formulae, retained installed closure and resolved keg identity; start supervised child with inherited stdin/stdout/stderr and terminal semantics. Release the global mutation lock before waiting for child completion.
5. Default to a no-install execution path after releasing the mutation lock. Resolve the executable from the selected installed keg, prepend executable directories of the selected formulae and verified dependency closure in native priority order, and preserve the rest of the caller environment. Execute the command directly with argument boundaries intact, or delegate sandbox execution to the supported native sandbox command. Native `brew exec` can automatically install missing packages, so use it as the execution backend only if a future native capability guarantees it cannot install at this stage. Native `brew exec` semantics remain the compatibility target for our public `brew exec` interface.
6. On child exit, reacquire mutation lock, finalize lease and last-use information, and update claim expiry. `--ephemeral` releases that session's claim and triggers scoped GC. `--keep` commits a permanent claim before execution, with normal manifest history. Return child's exit status while reporting cleanup failures separately.

### Ownership examples

| Situation | Outcome |
|---|---|
| `jq` already globally declared | Reuse; no temporary ownership needed to preserve it |
| `jq` previously installed for project A | Reuse; project retains its claim |
| Two simultaneous exec sessions use `jq` | Both lease it; cleanup waits until neither protects it |
| Cached exec followed by explicit install | Promote to permanent, link/mark as appropriate, retain active execution protections |
| Ephemeral exec followed by regular uninstall of a shared root | Remove declaration, preserve leased package until released |
| Child exits nonzero or is interrupted | Finalize normal session claim and preserve its status; reclaim when safe |
| Wrapper killed or Mac crashes | Recover from journal and process identity. Protect uncertain claims until known dead or manually resolved. |
| Tool starts a background process | Immediate child exit does not prove all descendants ended. Retain uncertain leases; default cached mode reduces accidental reclamation. |

Use process UUID, PID and process-start identity (and boot identity where applicable) to avoid PID reuse. Register pending sessions before spawn and finalize PID information once process creation succeeds. Persistent records complement kernel file locks. Handle Ctrl-C, SIGTERM, stdout piping, interactive TTYs and child process groups without double-sending signals or claiming complete protection after a descendant detaches. Test terminal behavior separately from noninteractive execution. An orphaned or detached session can conservatively retain its lease until expiry plus evidence it is inactive, or explicit user release.

**Shared-store limit:** `--skip-link` is not a guarantee that every transitive dependency stays off global PATH. Homebrew may link root dependencies or upgrade/reinstall formulae as needed. Use explicit selected executable paths for execution; avoid unlinking arbitrary packages. Document that this is shared-prefix execution. Fully isolated temporary environments and simultaneous incompatible revisions would require separate stores or stronger virtualization and are outside v1.

## 9. Project environments (phase 2)

Register a project's concrete Brewfile path explicitly and record a stable ID. For commands with `--project`, search ancestors for the nearest registered Brewfile. A repository cannot silently register itself or cause an arbitrary Ruby Brewfile to execute just because a user entered its directory.

Projects are always part of the protection union once registered, regardless of the current working directory. Missing project paths retain their last known roots. Provide `brew project move OLD NEW` and `brew project remove PATH` so users can retire projects intentionally. A project's normal apply may install its declarations and release its removed managed claims; it cannot globally prune packages owned by other manifests or unresolved drift.

Project execution uses the local validated Brewfile, a shared global prefix and native `bundle exec`/`bundle sh` environment selection. No automatic `.envrc`, shell hook or service start from merely changing folders. Project service start is explicit or follows a supported declared service option. Fail on incompatible formula versions, cask options or multiple taps with colliding identities; give both source manifests in the error. Standard project lockfiles remain independent.

## 10. Transactions, concurrency and recovery

Neither Homebrew nor a cask installer is transactional with a Git-tracked text file. Aim for convergent operations with trustworthy failure reporting.

### Mutation locking

A stable OS lock file is scoped to the resolved Homebrew prefix; also guard shared manifest paths if multiple prefix support is added. Hold the lock while reading, planning, installing, editing and removing. The lock must survive wrapper subprocess use, and crash release must not imply that native Homebrew completed. Nested managed calls from native subprocesses need recursion detection, not an indefinite lock wait. Prefer direct native backend calls and a lock owner marker in child environments. Distinguish the wrapper's own internal calls from ordinary user shell calls.

Running exec sessions are protected by leases after the mutation lock is released. Removals of leased roots or their dependencies are deferred. Upgrades can replace kegs or trigger reverse-dependent reinstall; defer operations that could affect leased closures, and conservatively wait or decline when effects cannot be proven disjoint. Do not hold a global lock throughout an interactive shell. This permits unrelated safe operations and avoids deadlocks when an executed command invokes the wrapper.

Raw native commands, other users and applications may modify the same prefix without cooperating. Compare inventory fingerprints before destructive steps and rely on Homebrew's native locks and dependent checks. A detected race aborts remaining destructive actions and reports a replan. A wrapper cannot guarantee coordination with all raw Homebrew invocations.

### Durable operation states

```text
planned -> manifest committed -> installing -> verifying
        -> removing -> verifying -> complete
        -> failed / interrupted / needs review
```

Journal intent before external changes. After each native action record its result and observed inventory. Treat a failed or cancelled native process as possibly having partially changed the prefix; refresh observations before any retry. A retry inspects reality rather than blindly replaying completed steps.

- If manifest publication succeeds but install fails, the new declaration remains and `brew status` identifies the missing package. The next apply retries.
- If writing or publishing the manifest fails, no package mutation starts.
- If uninstall fails after declaration removal, report the installed package as pending removal, with dependencies intact. Reapply when the underlying failure is solved.
- If inventory collection or desired-state parsing fails, keep state and postpone destructive reconciliation.
- If database write fails after a native action, leave recoverable operation markers, rescan and block GC when provenance is uncertain.
- If a user edits the file or switches Git branches mid-operation, retain their edit, stop destructive steps on mismatch, and replan.
- If the user asks to restore a snapshot, show the manifest delta and apply it against current available Homebrew versions. Application data and previously deleted binaries may not be recoverable through a manifest restore.

## 11. Edge-case acceptance matrix

These behaviors become acceptance tests. Each destructive-path test should assert both the intended removal and preservation of all unrelated/protected packages.

| Edge case | Expected behavior |
|---|---|
| Missing or broken symlink to global Brewfile | Fail with target path; explicit init/repair, no GC |
| Stow link and comments | Underlying file edited atomically; link and unrelated bytes preserved |
| Empty Brewfile | Valid desired zero roots, but full apply displays total-impact plan before removing adopted packages |
| Syntax error or dynamic Ruby | Refuse managed mutations/GC for affected ownership; preserve bytes |
| Unsupported Bundle ecosystem entry | Keep original entry; refuse unsafe use of the file until support/scope is established |
| Two identical entries | Deduplicate logical roots; preserve original source unless user explicitly normalizes |
| Duplicate name with conflicting options | Show file/line conflicts; no destructive plan |
| Formula/cask token ambiguity | Require package kind or unique resolution |
| Alias renamed, tap migrated or package disabled | Resolve known canonical ID, preserve source until safe normalization; report unavailable installs |
| Package disappeared from tap | Use installed receipt for observation and allow only verified targeted removal; no guessed dependencies |
| Formula installed both explicitly and transitively | Dropping explicit root leaves it if still reachable |
| Existing unlinked/keg-only/multiple-keg formula | Track physical versions and link state; handle native constraints without force |
| Multiple projects share dependency | Removed only after last qualifying root/lease releases it |
| New uncategorized native install | Show drift, protect during routine scoped cleanup |
| Existing manually installed GUI app | Leave alone when not in Homebrew inventory. Never scan `/Applications` for removal candidates |
| Cask app updates itself | Receipt plus native outdated semantics determine status; do not assume installed record describes latest app version |
| Running cask or service | Follow standard native uninstall lifecycle, handle stop failure, preserve data; prompt before broad disruptive change if plan impact requires it |
| Cask with privileged pkg/uninstall script | Display and delegate to interactive native Homebrew; never supply credentials or manually delete managed files |
| Pinned formula or native keep reference | Retain and explain; require explicit release before deletion |
| Private tap or per-item trust | Require explicitly supported trust declaration/action; preserve unrelated global trust |
| Tap referenced by undeclared retained package | Keep tap until references are released |
| Bottle unavailable or source-only package | Surface source-build requirement; allow explicit opt-in |
| Native dependency upgrade required for install | Explain discovered impact; honor lease protection; log actual upgrade |
| Native subprocess outputs malformed/truncated JSON | Treat inventory as unavailable; no destructive actions |
| Network offline | Use cached valid metadata when sufficient; retain desired state, report missing fetch/metadata; no destructive follow-on after failed install |
| Disk full or unwritable Brewfile | Fail before mutation when publication fails; preserve recovery journal if failure occurs later |
| Package already absent on uninstall | Clear still-present declaration if requested; no duplicate native deletion |
| Other native process changing prefix | Recheck facts, defer/abort destructive steps on mismatch |
| Kill during install/uninstall | Recover and re-inventory; retain uncertain ownership rather than guessing |
| Kill during temporary execution | Preserve lease until process/session is known inactive; GC later |
| Clock moves backward/forward | Active leases always protected; treat suspicious expiry changes conservatively |
| Unknown native flag or plugin command | Explain supported routing or explicit native escape hatch |
| Wrapper or Homebrew upgraded | Re-probe capabilities and migrate state safely; unknown versions/features can remain read-only |
| Rosetta and Apple Silicon prefix coexist | Bind state/locks and inventory to actual prefix and architecture; prevent cross-prefix accidental cleanup |
| Native brew finds our shim recursively | Detect identity mismatch and fail before calling it again |
| Child stdout used in a pipeline | Relay child bytes unmodified; progress on stderr; preserve exit status |
| Dry-run or plan | No manifest, package, ownership or trust changes; deterministic plan for a stable snapshot |
| GC repeated | No effect after convergence; cache policy and active lease protection respected |

## 12. Testing strategy and build order

Start by designing fixture formats and the adapter contract. Use a fake Homebrew executable with a simulated inventory, command log and configurable failure points. Unit-test pure planning and manifest edits without package installation. Real Homebrew integration tests should run read-only on the existing Mac, with mutating tests in an explicitly designated disposable environment that has no access to the user's real package state.

### Phase 1 — safe daily declarative wrapper

1. Rust CLI, configuration, native binary discovery and read-only passthrough.
2. Inventory adapter and fixture-backed canonical identity resolution.
3. Brewfile parser/editor with Stow symlinks, comments and syntax validation.
4. Pure planner, dependency graph, dry-run and status. Validate on this user's existing Brewfile and real inventory read-only.
5. Durable journal, locking, adoption/import and managed install/remove/apply. Test interrupted and partial operations against fake Homebrew.
6. Verified automatic orphan cleanup, standard cask uninstall, tap lifecycle and upgrade routing.
7. `brew exec` with cached/ephemeral/permanent modes, concurrent leases and child status handling.
8. Package the binary, test standalone usage, then introduce the optional PATH shim. Adopt inventory only after reviewing its plan.

### Phase 2 — projects and polish

Registered projects, project environment commands, shared garbage collection, version/pin management, history restore, completions, richer output and broader native-version compatibility.

### Phase 3 — optional extensions

Other package managers, a GUI, scheduled cache GC, composite manifests, and additional validated Ruby constructs. Evaluate each against the simple core contract before expanding scope.

### Completion criteria for v1

- The normal `brew install`/`uninstall` workflow stays in sync with the standard Brewfile.
- Removing a managed package cleans orphaned managed dependencies while preserving shared dependencies and temporary claims.
- A full apply detects and reconciles declared drift using a complete, reviewable plan.
- Repeated apply is idempotent. Native read-only commands work through existing shell tooling.
- `brew exec` supports caching, ephemeral cleanup and promotion, with concurrency, signals and recovery tested.
- Failure or interruption leaves a clear, recoverable state and preserves the latest user-authored manifest.
- No new package-manager prefix, source-build surprises, automatic zap or trust-store reset is required.

## 13. Adopting this on your current Mac

The current global file is `~/Brewfile -> ~/dotfiles/homebrew/Brewfile`, maintained by GNU Stow. It declares everyday formulae, GUI casks, and the current Malt trial tap/cask. The shell presently selects a Malt `brew` shim ahead of native Homebrew, which is available at `/opt/homebrew/bin/brew`.

The current macOS package policy prohibits automatic cleanup and requires review of removals. The proposed wrapper intentionally changes that policy for verified managed removals. Before enabling the wrapper for real, the policy needs an explicit update in your dotfiles AGENTS.md and the managed MACDOTS block in `~/.codex/AGENTS.md`, plus the relevant documentation. Until then, implementation testing on your Mac should stay read-only or use the fake backend.

First-run rollout:

1. Build and run `dbrew status` with the native backend explicitly configured while Malt remains available.
2. Validate the existing Brewfile and show native package ownership and drift. Establish whether any separate Malt-prefix packages require a distinct migration decision. Avoid treating them as native Homebrew inventory.
3. Review adoption choices for preexisting native formulae, casks, taps and trust entries. Write only the chosen declarative/retention changes.
4. Test planned installs/removals without using `brew bundle cleanup --force` on the user's system.
5. Enable the PATH shim only after the standalone workflow is accepted. Keep native Homebrew callable using its absolute path or the explicit escape hatch. Preserve the Stow-managed shell configuration and any local edits.

## 14. Implementation references

- [Homebrew Bundle and Brewfile](https://docs.brew.sh/Brew-Bundle-and-Brewfile) — DSL, install, environments, cleanup and version semantics.
- [Homebrew manpage](https://docs.brew.sh/Manpage) — native command flags and compatibility.
- [Homebrew inventory and SBOM reporting](https://docs.brew.sh/Homebrew-Inventory-and-SBOM) — installed keg records, runtime dependencies and install intent.
- [Querying Homebrew](https://docs.brew.sh/Querying-Brew) — structured JSON and inventory querying.
- [Homebrew tap trust](https://docs.brew.sh/Tap-Trust) — trust grants and non-official taps.
- [Homebrew versions](https://docs.brew.sh/Versions) — current rolling-release constraints.
- [Homebrew native source](https://github.com/Homebrew/brew) — inspect version-specific Bundle cleanup, add/remove, native exec, install and uninstall behavior.
- [Rust temporary files and persist](https://docs.rs/tempfile/latest/tempfile/struct.NamedTempFile.html) — staging and atomic-file mechanics.

Review complete when you have edited any recommended decisions above that you'd like changed. The remaining work is to turn this agreed design into code.
