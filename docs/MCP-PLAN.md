# frmnt MCP implementation plan

The local implementation and client setup are in the [MCP guide](MCP.md). The final release gate requires native package and client UI verification on a disposable Mac.

## 1. Launch and scope

Ship `frmnt mcp` as a local stdio server in the existing Go binary. Use the official MCP Go SDK. Pin its version after checking the repository's Go toolchain and exercising the first supported clients. Reserve stdout for MCP frames. Send bounded diagnostics to stderr and return progress separately when the client supports it. Read-only setup should work through the existing signed release and Homebrew distribution. [MCP Go SDK](https://go.sdk.modelcontextprotocol.io/quick_start/) · [MCP tools specification](https://modelcontextprotocol.io/specification/2026-07-28/server/tools)

| Proposed launch arguments | Scope and default access |
| --- | --- |
| `frmnt mcp --project-root /absolute/repo` | One registered project. Read and preview. |
| `frmnt mcp --project-root /absolute/repo --allow-project-write` | The same project, with confirmed package changes in the configured dedicated store. |
| `frmnt mcp --system` | The configured system Brewfile and selected Brew or Malt backend. Read and preview. |
| `frmnt mcp --system --allow-system-write` | The same system scope, with confirmed package changes. |

Clients can register both profiles as separate entries. Each process exposes only its scope's tools. Startup requires exactly one scope and rejects write flags for the other scope. Use an absolute path to the launched binary. Project profiles bind to a registered Brewfile inside the configured physical root. Scope comes from explicit startup configuration, so it works without the MCP Roots feature. The launched process's working directory has no role in selecting the target. [MCP architecture](https://modelcontextprotocol.io/docs/2026-07-28/learn/architecture)

Resolve the native backend, executable, prefix, and manifest from frmnt's user configuration and registry. A repository or tool call cannot select its own configuration or native executable. Report the effective target in status and mutation previews. Pin the scope identity for the life of the process and require restart when an operator changes it. Resolve the project and the manifest again at commit. Reject paths escaping the project root, manifest retargeting, and ambiguous or stale registrations. A trusted system configuration may intentionally use a symlinked Brewfile, including a Stow-managed file. Bind the physical target identity to the preview and preserve the link through the existing guarded writer. A project profile must refuse a manifest that aliases the configured system manifest. Validate dedicated-store isolation before using it. Project scope never acquires access to the system inventory or global package mutations through a fallback.

For a registered project in `ephemeral` mode, search and declaration listing remain available. Report that the project has no persistent store and refer users to `frmnt run` or `frmnt shell` for activation. Require an explicitly initialized dedicated store for project package writes in the first release. Existing CLI setup and registration remain the entry points.

## 2. Tool contract

Register the following names with either `frmnt_project_` or `frmnt_system_` as the prefix. Write-disabled profiles omit `apply_changes` from discovery and reject attempts to invoke it. Use typed input and output schemas, structured results with a short text summary, and explicit MCP annotations. Enforce access and approvals in the server as well. Annotations are client hints. [MCP tools specification](https://modelcontextprotocol.io/specification/2026-07-28/server/tools)

| Tool suffix | Inputs | Behavior |
| --- | --- | --- |
| `search_packages` | `query`, optional `kind`, `limit`, `cursor` | Search formulae and available system casks via Homebrew or Malt’s upstream public catalog. Return typed, canonical package identities where they can be resolved. Search may contact the backend's catalog. |
| `package_info` | `package` | Show metadata, relevant version or bottle information, declaration and installation state, and source. Identify missing or unverified fields. |
| `list_packages` | Optional `view`, `kind`, `limit`, `cursor` | List `declared`, `installed`, or `drift`. Default to `declared` for projects and `installed` for system. Project results concern the project's declarations and their verified dependency closure. For a missing store or unavailable inventory, report that state explicitly. |
| `status` | None | Summarize the manifest, backend and prefix, store health, and inventory verification. Include an actionable reason when changes are unavailable. |
| `add_packages` | Nonempty `packages` | Preview adding one or more declarations and installing the selected packages and needed dependencies. |
| `remove_packages` | Nonempty `packages` | Preview removing one or more declarations, with any safe uninstall or managed orphan cleanup identified separately. |
| `apply_changes` | `plan_id` | Verify policy, collect approval, then apply the exact preview. Return the operation ID and per-package outcomes. A retry looks up the original outcome. |
| `operation_status` | `operation_id` | Look up a recorded operation for this scope, including an interrupted change or partial failure. A project profile can only read its own operations. |

Use `{"kind":"formula","name":"ripgrep"}` and `{"kind":"cask","name":"firefox"}` as package references. A fully qualified tap name belongs in `name`. A bare name shared by a formula and a cask is resolved by the explicit kind. Return candidates if alias or tap resolution is ambiguous. Validate canonical identities and reject option-like input before reaching a backend. Stabilize sort order, bound query and batch sizes, and bind opaque pagination cursors to the scope, query, and snapshot or bounded result cache. A stale cursor requires restarting the listing.

Cover native formulae in both scopes and native system casks where the configured backend supports the requested operation. A project cannot add casks or activate services. Existing unsupported declarations may appear by kind in `declared` results with a support flag. GitHub releases can follow as a typed source through `releaseengine`, beginning with exact repository lookup and pinned release recipes. Keep its existing archive verification, project isolation, and credential policies. Optional ecosystems can be added individually once their scope, metadata, and mutation contracts are verified.

## 3. Shared Go architecture

```text
frmnt CLI / TUI                   frmnt mcp (stdio)
        |                                |
        +------ typed package service ---+
                         |
         config, scope resolution, catalog,
         manifest + reconcile + state
                         |
           existing Brew and Malt adapters
```

Create `internal/packages` for typed target resolution, catalog lookups, package views, and add/remove request construction. Extract the CLI browser's search and description logic from `internal/cli/browse.go` with a package DTO that the TUI maps to its own view. Reuse existing native search routes, canonical identity resolution, reconciliation, guarded manifest writes, and ownership state. Keep `internal/mcp` responsible for launch policy, protocol types, preview storage, approvals, and cancellation. Pass an explicit scope, `context.Context`, and the existing runner throughout. Use the configured absolute native executable, including the current dedicated-store source resolution. Do not rely on PATH or write shims.

Treat request construction as a tested integration point. The reconciler currently treats `install` and `project` differently. A `project` request can install every missing root for that project's Brewfile. An MCP add must stay bounded to the selection and its dependencies. Ensure remove cannot install missing packages or adopt undeclared inventory. Add narrow, typed reconciliation options only where the current requests cannot express these rules. Existing CLI and TUI behavior should have parity tests around the extracted logic.

## 4. Mutation lifecycle

1. **Preview.** Validate the scope and requested IDs, resolve aliases, and run a read-only preview. Show the Brewfile diff, affected native prefix, requested changes, dependency side effects, and blockers. An add for an already declared and installed package, or a remove for an absent declaration, returns `no_change`. An installed unmanaged package absent from the target manifest is ineligible for this remove tool. Adding an already installed package reports the new declaration separately from any native install. A malformed Brewfile or unverified observation is an explicit error.
2. **Review.** Save a short-lived, bounded preview under an opaque ID bound to the server instance and scope. On `apply_changes`, ask for user approval through a supported client interaction that presents the exact preview. A `confirm: true` tool argument or an echoed plan ID cannot establish approval. Verify per-call approval behavior in each supported host. Where the server cannot obtain a user decision through the client, provide the preview and show the CLI command the user can run themselves. Perform approval outside the mutation lock.
3. **Revalidate and commit.** Recompute once under the existing cross-process lock. Compare target identity, manifest content, applicable config and backend identity, and material effects, including dependency removals, retained requested packages, and relevant lease or dependency changes. Expire or reject stale plans with `plan_changed` and a fresh preview path. Add a precondition checked by the reconcile engine for every MCP write. Its current `Confirm` hook applies to pruning or zapping, and `Prepare` can write before the engine takes its lock. Require an already provisioned store and ensure the locked precondition runs before related state, manifest, or package writes. Run existing cask collision checks, bottle checks, and ownership checks. Reject source builds, trust changes, and undeclared tap installation in the first release.
4. **Report and recover.** Record one durable operation for an approved apply. Make a plan single-use for mutation while allowing duplicate calls to retrieve in-progress or final results. Use the existing operation journal and add a durable mapping from plan ID to operation ID so a reconnect can resolve an uncertain reply. Bind recovered status to the same project or system scope. Surface declaration changes and actual native outcomes independently, including requested packages still installed and why. After cancellation or native failure, report any completed actions and uncertainty. A committed operation is resolved by a fresh observation and journal status. Never retry a native write blindly or promise rollback of native side effects.

System removal can uninstall an explicitly removed package and collect frmnt-owned orphan dependencies within the verified affected closure. Project removal first drops the declaration. A package required by another registered project, protected by a lease, or otherwise retained under existing policy stays installed. Eligible project cleanup uses the same ownership and protection checks as the reconciler. Assembly of the preview must distinguish `blocked` from an expected retained-on-disk outcome. If a batch has preflight blockers that prevent a requested edit, return the blocked IDs before any writes. If native work fails partway through, report each requested package as completed, retained, failed, or skipped. Existing ownership and inventory checks govern both Brew and Malt.

Suggested stable errors include `project_unregistered`, `store_unavailable`, `scope_changed`, `kind_unsupported`, `package_ambiguous`, `inventory_unverified`, `approval_required`, `plan_changed`, `dependency_blocked`, `lease_conflict`, and `partial_failure`. Return compact warnings and remediation alongside the code. Omit secrets, unrelated user paths, and raw native command output from tool results. Treat catalog text and Brewfile content as untrusted data.

Keep broad pruning, cache cleanup, zapping, force removal, self-upgrade, and arbitrary command execution out of the initial MCP surface. Keep `frmnt exec` and `frmnt run` available through the CLI. Native installers can execute code under the user's account, so package installation remains an approval-bearing action even in the dedicated store.

## 5. Implementation phases

| Phase | Narrow deliverable | Acceptance gate |
| --- | --- | --- |
| 1. Catalog service | Extract typed search, metadata, and package identities from the CLI browser. Preserve existing TUI adapters. | Fixture coverage for Brew, Malt, kinds, aliases, ambiguity, malformed output, disabled kinds, and cancellation. Existing TUI search tests pass. |
| 2. Read-only MCP | Add `frmnt mcp`, separate startup profiles, list/status/search/info, and scoped operation lookup. | A real stdio client discovers and calls the expected tools. Check stdout framing, project isolation, absent stores, partial inventory, scope changes, and pagination. |
| 3. Change previews | Add typed batch add/remove handlers. Build expected manifest diffs, change reports, and scoped plan IDs. | Verify previews do zero writes, including for symlinked manifests and missing project stores. Cover shared roots, duplicates, blockers, cask collisions, and the `stow`/`zstd`/`deno` multi-removal regression. |
| 4. Project writes | Add per-call approval, locked revalidation, bounded reconcile requests, and durable operation lookup. Enable opt-in project writes. | Test denied approval, replay, concurrent CLI edits, symlink retargets, shared dependencies, active leases, cancellation, and process death. Verify zero global Brewfile or system backend mutations. |
| 5. System writes | Enable the separately opted-in system profile. Reuse the same commit flow with native Brew and Malt adapters. | Test real scope routing against isolated fixtures, qualified IDs, Brewfile symlinks, declared-but-uninstalled packages, retained dependencies, partial failure, and unchanged shims. Verify in a disposable macOS environment before release. |
| 6. Client and release integration | Document client registration and previews, run the supported client approval matrix, and package through existing frmnt releases. | Exercise a release-built binary in a compatible MCP client for each profile. Check existing signed release and Homebrew jobs. Document the CLI fallback for clients without compatible approval support. |

Read-only MCP can ship after Phase 2. Mutations can ship once the corresponding scope passes its approval and isolation gates. Use fake runners and disposable state for development tests. A documented disposable Mac exercise covers native integration without operating on the user's real package state.
