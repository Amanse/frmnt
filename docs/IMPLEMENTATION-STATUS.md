# Implementation and verification report

December 19, 2026 — automated workflow completed on local main. The active code commit for the release binary is `4846005`.

## Delivered

- Go CLI for Apple Silicon macOS, standard Brewfile parsing and atomic symlink-preserving edits, strict YAML configuration, typed Homebrew and Malt adapters, and independent inventory verification.
- Pure desired-state reconciliation and drift classification, owned-package garbage collection with verified dependency protection, durable SQLite journal and transactional state, and shared protection for project roots and temporary execution leases.
- Bubble Tea v2 and Lip Gloss drift editor with fuzzy filtering, per-row import/removal decisions, protected entries, selection feedback and terminal-width handling.
- Cached/ephemeral/permanent execution, physical keg executable resolution, project registration/relocation/removal and project shells, history and manifest restoration.
- Optional MAS, VS Code, Go, Cargo, npm, uv and Krew adapters with explicit YAML enablement, typed native operations, and package-manager tool ownership protection. These adapters are fixture-tested and remain off by default.
- Optional standalone `brew`/`malt` shims, installed only on explicit invocation into the frmnt-owned shim directory; original shell aliases and preexisting Malt shim are unaffected.

## Worktrees and commits

All implementation branches were independently reviewed and merged into local main, with subsequent integration fixes reviewed in fresh sessions. No human approval gate remains. The separate branches and attached worktrees are retained for audit and diffs.

| Branch | Reviewed tip | Work |
|---|---|---|
| `review/01-config` | `96f0de2` | config / process runner |
| `review/02-homebrew` | `509493c` | Homebrew observation |
| `review/03-malt` | `1e951d0` | Malt observation |
| `auto/04-manifest` | `a6cf376` | manifest parser/editor |
| `auto/05-planner` | `a1422be` | graph / planner |
| `auto/06-verify` | `cef3406` | native physical verification |
| `auto/07-state` | `db7fcc7` | durable state and locks |
| `auto/08-mutate` | `837e916` | typed mutation adapters |
| `auto/09-shim` | `0ca3857` | optional shim |
| `auto/10-execenv` | `3e0ca2f` | formula execution, process tracking |
| `auto/11-registry` | `0d094fc` | optional package registries |
| `auto/12-gotools` | `c19a169` | Go tools |

Integration review corrected the original global-root scope leak, cross-backend cask removal checks, first-use shim directory preparation, canonical identity/alias handling, stale project root protection, incomplete-state handling, and the release of uncertain interactive execution leases. Regression tests cover these classes. Local commits are unsigned because the inherited GPG signer was inaccessible during the development session; global signing configuration was not changed.

## Automated verification

- `go test -race -count=1 -mod=readonly ./...` passed for all 18 packages (plus the command package, with no tests).
- `go vet -mod=readonly ./...` passed.
- `go mod tidy` completed using pinned module dependencies and a workspace-local Go 1.26.8 compiler. No system-wide Go installation occurred.
- The stripped `darwin/arm64` Mach-O binary is at `bin/frmnt`, version `0.1.0-dev`, about 6.9 MiB. SHA-256 `4cb33a8dcc66f47562e167e93b826a676f3419578705b526dba5b2477f719e65`.
- Live read-only test against actual native Homebrew and the current Brewfile returned `verified=true`, 70 formulae, 21 casks, one tap, and zero pending installs, removals or drift.
- Live read-only test against the current separate Malt prefix returned `verified=true`, empty inventory, and zero pending actions.
- Both smoke configurations left their state database paths absent. Mutation integration tests used fixture backends and temporary manifests. The actual Mac Brewfile, installed packages, shell configuration and Malt shim were left untouched.

## Remaining release constraints

This is a locally built development release, with native package-changing commands tested against fixtures, not a disposable real package store containing applications. A signed public distribution and production activation remain deployment work. Optional ecosystem CLI output has fixture coverage but is not live-validated against all of the optional tools.

Malt cask dependency edges and some artifact destinations cannot be independently proven from its current database schema. GC blocks uncertain removals. Cross-backend casks are conservatively limited to one management backend when artifact disjointness cannot be proven. Interactive/uncertain process exits retain leases until deliberately released. Unsupported advanced or executable Ruby Brewfile constructs fail closed. Exact version lockfiles and transactional binary/application data rollback are outside the rolling-release backend contract.

The Mac's existing package policy remains applicable. Activating managed automatic cleanup and the optional PATH shim on the real system requires the separate deployment/policy-edit workflow described in the execution plan; the shipped binary does not automatically activate itself.
