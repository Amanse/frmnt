# GitHub release packages and self-management

**Status:** Global activation, project sessions, transient execution and signed self-management and cleanup implemented, 22 December 2026
**Target:** frmnt after v0.1.1, Apple Silicon macOS
**Baseline:** `871b733` (`main`, v0.1.1)

## 1. Desired experience

frmnt should be able to manage a precompiled CLI tool published as a GitHub release asset even when no Homebrew or Malt formula exists. frmnt itself should use the same package installation mechanism, with additional safeguards for updating or removing the package manager that is currently running.

| Workflow | Proposed command |
| --- | --- |
| Guided installation from a release | `frmnt install --github owner/repo` |
| Declare and install a release package | `frmnt install --github owner/repo --asset NAME --bin command=PATH` |
| Preview or reconcile all declarations | `frmnt plan` / `frmnt apply` |
| Preview the release store independently | `frmnt plan --github` |
| Upgrade a GitHub package | `frmnt upgrade --github owner/repo` |
| Upgrade everything, including eligible frmnt updates | `frmnt upgrade` |
| Uninstall a release package | `frmnt uninstall --github owner/repo` |
| Install frmnt from an initial bootstrap executable | `./frmnt self install` |
| Inspect and upgrade frmnt | `frmnt self status` / `frmnt self upgrade` |
| Roll back to a retained frmnt version | `frmnt self rollback` |
| Remove the managed frmnt installation | `frmnt self uninstall` |
| Run a release tool temporarily (later phase) | `frmnt x --github owner/repo -- command args` |

The first version containing self-management is bootstrapped by downloading and verifying its release archive. Future upgrades and installations use frmnt directly. The v0.1.1 CLI predates this capability and cannot bootstrap itself through these commands.

The short GitHub install command opens a picker for the eligible release assets and lets the user identify the intended command exports from the verified staged archive. Reuse the existing Bubble Tea selection UI. A noninteractive invocation uses an existing recipe or supplies `--asset` and `--bin` explicitly. Once saved, the recipe is repeatable without a picker. A dry-run displays available metadata and describes any unresolved export selection without downloading or extracting the asset.

## 2. Architecture decisions

| Decision | Recommended default | Rationale |
| --- | --- | --- |
| Package format | GitHub uploaded release assets | Supports binaries without writing a native formula |
| Native package manager | Keep the current Brew/Malt selection | Either backend continues to own its own packages |
| Declaration | `Brewfile.frmnt` alongside the existing Brewfile | Native `brew bundle` can continue consuming the original Brewfile |
| Package ownership | A frmnt-owned, backend-independent release scope | Switching Brew/Malt cannot duplicate or lose release ownership |
| Version policy | Exact release tag or `latest`, resolved in a lockfile | Repeated applies reproduce the same release until explicitly upgraded |
| Executable paths | Stable frmnt-owned launchers, versioned immutable payloads | Updates switch a pointer and leave running versions intact |
| Installation privilege | User-owned directories, no sudo | Native prefixes and Malt's existing shim remain under their own ownership |
| Initial platform | `darwin/arm64`, standalone native CLI binaries | Matches current supported runtime and avoids arbitrary installer scripts |
| Downloads | Exact qualified repository and release asset, mandatory SHA-256 verification | Identifiable provenance and detected asset changes |
| Self-update trust | Embedded frmnt release signing key and signed release manifest | Every automatic self-update has an independent authenticity check |
| Self-removal | Dedicated, explicit uninstall path with recoverable last version | Ordinary declarative reconciliation cannot remove the active manager |

A plaintext `github` directive inside the main Brewfile would make it invalid for native Bundle. The companion is therefore an intentional part of frmnt's declarative model. Both files can be committed in the same dotfiles or project repository. The standard Brewfile contains native declarations, and the companion contains frmnt-specific release declarations.

## 3. Manifest and version resolution

### File layout

Given the configured native manifest `~/Brewfile`, locate the companion alongside its physical target, `Brewfile.frmnt`. This matters when `~/Brewfile` is a Stow symlink to dotfiles. Resolve and validate the selected manifest path once, preserve the symlink, and apply the existing guarded atomic edit behavior to the companion. Allow an explicit global companion path override in config if the user wants different placement. For registered projects derive the companion from the registered Brewfile path.

A missing companion means that the release declarations are absent. It is an empty desired input only when no previously managed companion exists. If a previously recorded companion vanishes or becomes unreadable, report the failure and block release removal until the user restores it or explicitly authorizes decommissioning it. A successfully parsed existing empty file does authorize normal release reconciliation, subject to self and lease protection.

### Proposed syntax

```ruby
# Brewfile.frmnt
# Example using the proposed future signed frmnt release asset naming convention.
github "Amanse/frmnt", version: "latest",
  asset: "frmnt_{version}_darwin_arm64.tar.gz", bin: { "frmnt" => "frmnt" }

# Pin an exact tag. The repository and asset names below are illustrative.
github "example/tool", version: "v1.4.0",
  asset: "tool_{version}_macos_arm64.tar.gz",
  bin: { "tool" => "tool-v1.4.0/tool" }
```

`github` is the only new directive initially. The existing literal lexer and parser can be reused for the companion with a dedicated allowed-directive set. Reject executable Ruby, dynamic interpolation, arbitrary URLs, installation scripts and unknown options. Support parenthesized or continued literal fields using the parser's tested line rules. For an exact tag, a `sha256` value can be provided in the declaration. For a publisher that distributes checksums in a separate release asset, `checksums: "SHA256SUMS"` selects the exact checksum asset. Defaults are `version: "latest"` and the verification policy described below.

`asset` is an exact filename after replacing approved placeholders `{tag}`, `{version}` (one leading `v` removed), `{os}` (`darwin`) and `{arch}` (`arm64`). No glob or regular expression matching. `bin` maps each exported command name to a regular executable path relative to the archive extraction root. A single raw binary may use its asset root filename. A package may expose multiple commands. Reject duplicate commands, conflicting case or Unicode aliases on the host volume, and escaping paths.

Canonical package identity is `github:owner/repo`, with the slug normalized case-insensitively. On first successful resolution store GitHub's immutable numeric repository ID. A later repo slug transfer or replacement requires explicit migration or reauthorization. A repository may only have one version policy per manifest and scope. This prevents ambiguous package identities; separate project activations may still use distinct versions.

### Lockfile

Store a versioned JSON lockfile at `Brewfile.frmnt.lock`. It contains per-platform resolved package records.

```json
{
  "schema": 1,
  "packages": [
    {
      "source": "github:example/tool",
      "repository_id": 123456,
      "policy": "latest",
      "manifest_fingerprint": "sha256:...",
      "platform": "darwin/arm64",
      "tag": "v1.4.0",
      "release_id": 1234567,
      "asset_id": 9876543,
      "asset": "tool_1.4.0_macos_arm64.tar.gz",
      "size": 12345678,
      "sha256": "...",
      "verification_policy": "github-digest",
      "exports": { "tool": "tool-v1.4.0/tool" }
    }
  ]
}
```

- `apply` with unchanged declarations uses an existing lock. An explicit install or first application may resolve a new entry, and commits its lock after verification. `latest` means track the upstream stable release during upgrades, so repeated applies do not install a different version unexpectedly.
- `upgrade` resolves newer candidates and presents old/new tags, digests and source. Exact tags remain pinned. Known semantic downgrades need an explicit rollback or changed pinned declaration. Non-semantic tags can be used by exact name, with `latest` changes displayed as upstream-selected revisions.
- `plan` and `--dry-run` can retrieve metadata when needed to show a candidate but never write manifests, locks, caches, state databases, receipts or installed files. A missing local lock or offline metadata produces a clearly labeled unresolved plan. Cached verified records allow offline inspection.
- A re-uploaded or replaced asset under an already locked tag is reported as a changed identity. No silent digest replacement. Require a new version or a specific reviewed lock refresh that acknowledges the old and new digests. For frmnt itself, signed release sequence and manifest identity also protect against replay.
- Lockfiles contain no credentials or signed download URLs. They may be committed for reproducibility. Actual installed state remains local and is verified separately from the lockfile.

## 4. GitHub resolution and verification

Create `internal/githubrelease` as a source adapter. It knows GitHub's REST API and artifact identity but has no access to installation prefixes or ownership state. Its public contract is typed resolution and download methods using injectable HTTP transport, clock and optional credentials. There is no shell command construction.

1. Resolve the exact repository and numeric ID. Use the stable latest release endpoint for `latest`, or the release-by-tag endpoint for a pin. Drafts are always rejected, and prereleases are allowed only when explicitly pinned and authorized. GitHub's latest endpoint excludes drafts and prereleases. The release order is not assumed to be SemVer. [Release API](https://docs.github.com/en/rest/releases/releases)
2. Select exactly one uploaded asset with the resolved filename and verify its metadata and platform. Ignore GitHub's autogenerated source tarballs. Record an asset ID, expected size, SHA-256 and provenance policy before any download.
3. Use GitHub's release asset API with `Accept: application/octet-stream`. Support a direct response or HTTPS redirect. Never pass an authorization header to a redirected host. Validate redirect destinations against supported GitHub asset delivery hosts, cap redirect hops and request time. Decode bounded responses, handle missing/empty metadata, cancellation, malformed statuses, rate limits and pagination. Cache only during authorized operations, with conditional requests when appropriate. [Asset API](https://docs.github.com/en/rest/releases/assets)
4. Stream bytes to a private staging file, hashing while downloading. Enforce expected size and maximum download size. Compare SHA-256 with the lock and all configured sources. A failed or interrupted download leaves the active version intact. Only rename a verified complete artifact into the content-addressed cache.

### Verification policy

| Policy | Behavior |
| --- | --- |
| Manifest SHA-256 | Exact digest for a pinned asset, checked as supplied |
| GitHub asset digest | Use the SHA-256 value in the asset API when available |
| Publisher checksum asset | Parse a bounded checksum list and select one exact matching filename. If the GitHub digest is also present, both values must agree |
| Verified provenance (optional for third parties) | If a package declares a supported attestation or publisher-signature policy, verify it and reject any downgrade to a weaker policy |
| frmnt release | Mandatorily verify the signed frmnt release manifest with an embedded public key before installing or executing the new binary |

A digest proves that the downloaded bytes match the expected artifact. Authenticity also depends on the trusted source and, for signed policies, the signing identity. Generic release packages require explicit source intent. A global user-maintained declaration followed by `apply` provides that intent. A newly registered project does not silently authorize a previously unseen executable from a GitHub account. Project package source and export changes are shown during registration or first execution and authorized before downloading or running. Remember authorization against the exact recipe fingerprint, repository ID and verification policy.

### Private repositories

The implementation supports anonymous public access and an explicit private-repository credential provider. Reuse an existing GitHub CLI login (`gh auth token --hostname github.com` through a validated absolute executable) or an explicitly selected environment token. The default public requests are anonymous. Configure credential use per repository or policy, and scope it to GitHub's API origin. Never log, persist in a Brewfile or lock, print in errors, or forward a token off-origin. Treat 401, 403 and ambiguous 404 as authorization or unavailable-source failures, not empty inventories. Self upgrade from a verified local release archive remains possible if authentication or internet access is unavailable. The credential helper is optional; frmnt's local package operations do not depend on gh being installed.

GitHub API references and verification guidance are listed in section 12.

## 5. Store, installation and ownership

Use an independent release store rooted at a configurable `paths.releases` (default `~/.local/share/frmnt/releases`). The new root must be physically distinct from native prefixes, the dedicated project Homebrew store and state/config paths. Reuse the physical containment, file identity and symlink boundary lessons from v0.1.1.

```text
~/.local/share/frmnt/releases/
  .frmnt-release-store
  launcher/frmnt-launcher             # stable, versioned-protocol launch helper
  global/
    active.json                       # atomically published activation map
    bin/                              # stable command links to the launcher
    packages/<id-key>/<artifact-key>/
      payload/                        # immutable, verified files
      receipt.json
  projects/                           # later: per-project activation directories
  cache/                              # later: disposable exec versions/leases
  archives/sha256/<digest>/asset      # verified shared download cache
  staging/<operation-id>/
  recovery/                           # self recovery artifacts where needed
```

The store owner marker, receipts and directory structure are frmnt's proof of ownership, combined with real file identity and expected digest/manifest records. They do not confer ownership over any unrelated existing file. Package/version directory keys are derived from canonical identity and artifact digest, not raw release tags or remote paths. Receipts contain the exact source, platform, lock digest, package generation, exported paths, file metadata and hashes. Inventory compares receipts with actual files, export mappings and launcher ownership. If a receipt or active mapping is absent, inconsistent or corrupt, report drift with the affected package blocked. Do not adopt arbitrary PATH binaries or recursively delete an unknown directory.

### Filesystem and format restrictions

- Support raw Mach-O executables, `.tar.gz` and `.zip` with regular files and directories. No `.pkg`/`.dmg`, source builds, symlink or hardlink archive entries, special devices, extraction hooks, arbitrary scripts or external install commands in v1.
- Reject absolute paths, traversal, duplicate entries, backslash ambiguities, case/normalization collisions, special/control names, setuid/setgid bits and oversized archives. Bound compressed and expanded bytes, file count and member size. Extract through Go's archive packages into a private directory with exclusive file creation and verified parents. Never invoke `tar`/`unzip` with an untrusted archive against live paths.
- Preserve only supported permission bits and give executable permission to declared binaries. Verify each exported executable is a valid arm64 Mach-O or an arm64-containing universal binary. Where feasible inspect load commands for macOS target requirements and unexpected external libraries. Respect macOS signing and execution policies and keep publisher bytes unchanged. Native dependencies must be independently declared in the native Brewfile. V1 release packages are intended for self-contained CLI binaries and bundled libraries; arbitrary runtime dependencies and loader behavior are outside this first format.
- Use the restrictive physical-path validation for the store root, staging directories, active index, launcher, export directory and managed versions. Do not overwrite unrelated files or symlinks, including host commands named `brew`, `malt`, or other frmnt shim names. Reserve `frmnt` and the internal launcher command for the official self package. Report collisions with currently reachable PATH commands before activation, with explicit opt-in for intended shadowing. Never replace existing native executables or modify shell startup files automatically.

### Installation transaction and recovery

```mermaid
flowchart LR
    M[Manifest and lock] --> P[Release plan]
    P --> R[Resolve exact asset]
    R --> V[Download and verify]
    V --> S[Stage and validate payload]
    S --> J[Record prepared transaction]
    J --> A[Atomically publish activation map]
    A --> C[Commit lock and ownership journal]
    C --> G[Collect unreferenced versions]
    J --> X[Recover interrupted operation]
    A --> X
```

Acquire locks in a documented global order (manifest lock, then release-store locks sorted by scope). Slow metadata and downloads can happen before the final locked phase, but recheck manifest bytes/identity, active generation, source and asset identity before committing. Downloads and staging are idempotent by digest. Do not mutate existing payloads in place. Publish a version directory only after all checks and its receipt are durable.

Create a small journal record for each operation with the previous and proposed active map, manifest and lock identity, owned export paths and phase (`prepared`, `activated`, `committed`, `failed`). Use same-volume temp files, atomic rename, and fsync file/directory boundaries for the activation map and receipt. The filesystem, SQLite and manifest edits are separate durability domains; a recovery pass compares them and completes or reverses prepared operations with known ownership. Do not pretend that all three stores are transactionally atomic. A failed apply should preserve the old runnable version and leave sufficient information to retry. No install or delete proceeds while relevant state is unrecognizable.

The active map is a complete, atomically replaced mapping of command name to verified package generation and executable. `global/bin/<command>` links to a small stable frmnt launcher that looks up the current generation by command name. Prepare new owned links before activation and remove obsolete verified-owned links after the map switches. During a crash or partial operation a newly created link may report that it has no active package; it must never execute an uncommitted version. Existing exports keep a stable command path across upgrades, which also solves stale shim paths. No arbitrary existing `~/.local/bin` file is rewritten. `frmnt env` prints the explicit PATH opt-in for the release bin directory.

### Process lifetime and garbage collection

For launcher-managed commands, acquire the release lock, select the active generation and record a generation-specific lease before releasing the lock and starting the child process. Keep a persistent reservation from the start, report process start identities, and route signals, child process groups and exit status through the existing tracked-execution behavior. Release the reservation only when completion is established. Uncertain background or crashed executions retain protection. The launcher uses the latest committed map for each new invocation; a concurrent upgrade does not change binaries or libraries inside the old generation being used. The stable launcher protocol is small and versioned; it only resolves verified local activations and tracks lifetimes. It does not perform package management or network operations.

Removal drops the declaration and active entry, removes only exact owned export links, and collects unreferenced owned payload versions when no live/retained lease, activation or recovery reference requires them. A direct bypass of the launcher (running an absolute private payload path) is outside normal managed execution. If liveness cannot be established, retain the generation for explicit safe cleanup. Preserve an independently verified last-known-good frmnt version even when ordinary version retention is zero.

Archive cache GC is separate from installed generation GC. It accounts for global, project and transient references, recovery artifacts, and pending journal entries. It can remove verified cache blobs when they have no required references and retention policy permits it. It never removes a file from native Homebrew/Malt cache paths.

## 6. Fit with existing frmnt components

| Component | Change |
| --- | --- |
| `internal/model` | Add a canonical GitHub package kind and explicit independent release inventory scope. Keep `Config.Backend` limited to Brew/Malt. Use model contracts for visible IDs and plans, with typed release records for versions/assets |
| `internal/manifest` | Parse and edit the companion using a dedicated directive schema. Preserve literal source and guarded file writes. Add lockfile parsing and deterministic serialization |
| `internal/config` | Add validated release store path, optional companion override and nonsecret GitHub credential policy. Reject root/prefix overlap and symlink aliases |
| `internal/githubrelease` | Resolve releases, verify source/policy, download bytes with bounded IO and no installation side effects |
| `internal/releasestore` | Verify filesystem ownership, stage payloads, write receipts, publish activations, maintain cache and version leases, recover transactions |
| `internal/releaseengine` | Reconcile declaration plus lock plus release-store inventory into install, remove and explicit update actions. Reuse shared plan/result types where appropriate, but keep asset-aware operations typed |
| `internal/state` | Persist a release scope and version-aware operation/lease records independent of selected native backend. Keep legacy native state readable and preserve old schema contracts |
| `internal/cli` and TUI | Route `--github` before native engine construction, merge per-scope status/plan/apply/upgrade/GC outputs into one JSON document and expose progress, conflict, blocked and retained states |
| `internal/execenv` | Extend command resolution with verified release generations and project-root PATH construction in a later phase. Keep source identity and lifetime explicit |
| `internal/shim` | Use the stable verified managed launcher path when creating new frmnt shims. Offer an explicit repair/migration for older exact frmnt-owned shims |
| `cmd/frmnt-launcher` | Small direct launcher, with stable activation/lease protocol. No configuration-driven shell code or native package manager dispatch |
| `internal/selfmanage` | Official release policy, bootstrap, self-upgrade validation, activation, rollback and explicit self-uninstall |

A release scope is independent from native state. Extend `state.Scope` with an explicit release-manager identity, leaving the native config and native readers limited to Homebrew and Malt. The release engine must not append global release packages into both native snapshots as if each native backend owned them. `frmnt --backend brew` and `frmnt --backend malt` observe the same release inventory. A release-only command must also function when no native backend is installed or the configured native backend fails inventory validation.

The native planner models installed package membership and dependency graphs. Release planning also models tag, asset identity, executable exports and activation. Do not encode an archive update as a delete-then-install native action. Share CLI/result rendering, canonical IDs, safe file helpers and state locks; introduce a typed update action so old/new payloads remain explicit.

Full `apply` and `upgrade` preflight all relevant components and produce per-scope outcomes. A successful native package mutation cannot generally be rolled back on a later GitHub failure. Report the actual partial outcome, keep each scope recoverable and allow retry. Always schedule self activation last after other requested operations and release state commits.

Global custom packages are separate from project/exec-only releases. A later project scope gets its own activation per registered Brewfile, so two projects can require different versions without flipping the global executable. They may reuse verified content-addressed archives. Temporary packages never appear in the global manifest or global executable directory unless explicitly promoted. `gc --projects` only collects the disposable project/exec scopes. It must not affect global release packages, the self package or its recovery versions.

## 7. frmnt self-management

### Identity and bootstrap

Reserve `github:amanse/frmnt` and the `frmnt` export for the built-in self package. The built-in recipe uses the official GitHub repository identity, platform-specific asset format, expected executable path and signing policy. Generic declarations for this canonical source are allowed only when they match the official recipe and verification rules. A project or one-off execution may not install the manager as its disposable package. No other repository can export the reserved `frmnt` name.

`frmnt self status` classifies the running executable and active installations using `os.Executable`, resolved paths, physical identity, managed receipts and the verified native inventory when necessary.

| Current installation | Bootstrap behavior |
| --- | --- |
| Downloaded executable or source build | Run `./frmnt self install` to install a verified official release into the owned store. Leave the bootstrap file in place |
| Already managed GitHub installation | Report the existing installed version; repeated install is idempotent |
| Installed via Homebrew or Malt | Report the native owner and path. A GitHub migration explicitly installs a separate managed copy first and verifies the stable launcher before offering native removal from the new installation |
| Ambiguous or damaged installation | Report paths and recovery guidance. Refuse to overwrite any unknown executable or invent an ownership record |

`self install` writes an ordinary matching GitHub declaration to the companion (initially `latest`), so the installation is reproducible and regular `frmnt upgrade` can update it. It also installs the trusted stable launcher. Bootstrap credentials are optional for public assets; private assets need a credential provider or a verified local release archive. Source build and existing binary bytes are not adopted as an official signed release merely because their executable name is frmnt. Local installation verifies the official release manifest/signature and asset digest.

The bootstrap reports the exact stable executable path and whether the current PATH would still resolve an external copy. It prints the explicit environment opt-in and a command to verify `frmnt self status` from the newly installed launcher. It must not claim the self-managed binary is active in the user's shell when an existing alias, function or earlier PATH entry still selects something else.

Self commands must route independently of native inventory and use only the validated release store and self declarations. If regular config cannot be parsed, a special read-only recovery/status mode can explicitly select a validated release root and show recovery candidates. Changing or purging state through recovery still requires identity and ownership verification.

### Official release trust contract

Starting with the first self-manageable release, publish these assets.

- `frmnt_<version>_darwin_arm64.tar.gz` with `frmnt` and the launcher as regular files.
- `release-manifest.json` containing schema, official repository identity, exact version/tag, platform, minimum OS, archive filename, size, SHA-256, expected executable paths, launcher protocol, compatible state schema range and monotonic release sequence.
- `release-manifest.sig` containing an Ed25519 signature over the exact manifest bytes, and `SHA256SUMS` for manual verification.

The Go bootstrap and self manager embed the trusted public key and verify signatures using the standard library. The private signing key is controlled by the maintainer and never committed or distributed with the binary. Define key rotation and emergency recovery before enabling unattended self updates. A new key must be authorized by the existing trust anchor or installed through an explicit independently verified bootstrap. Signed release sequences prevent silent replays or downgrades. The current v0.1.1 GitHub release includes a digest but lacks this signed manifest. It remains usable as the manual starting point to obtain the next trusted release; it is not an automatically trusted self-update artifact.

If the owner elects to publish GitHub artifact attestations in addition to signing, verification is bound to the official repo ID/workflow. A published attestation is complementary provenance, and it must be checked to have any effect. The embedded-key scheme avoids requiring `gh` as a mandatory dependency of frmnt upgrades. Enable immutable releases or equivalent release controls when available; signed digests remain authoritative even if a remote administrator can replace a release asset.

### Upgrade flow

1. Resolve and verify the official release manifest signature and expected repository, version, sequence, platform, launcher protocol and state schema compatibility. `self upgrade --dry-run` shows this without touching the live store. Normal `frmnt upgrade` considers the self declaration if present and floating.
2. Refuse known downgrades through the normal upgrade path. Stage the signed asset into a new immutable version directory and verify both executable files against the manifest/archive. Keep the current version runnable during download and verification.
3. Smoke-test the trusted candidate through its absolute staged path. Require `version` and a small self-check protocol to succeed against a temporary config and fixture state. Isolate this check from user package mutations. It may inspect compatibility metadata but must not migrate the live state or apply a manifest.
4. Under the ordered locks, revalidate the exact existing activation and journal the proposed switch. Atomically publish the new self activation and the compatible launcher upgrade if required. Launcher protocol changes must be backward compatible across the activation or use an explicitly tested two-step migration. Stable export links and existing stable frmnt-owned shims continue resolving the active version.
5. Finish current work using the original process version. Print `frmnt updated from X to Y; the next invocation uses Y`. Do not re-execute the whole command under the new binary. Retain the old runnable version as a verified rollback candidate and keep any other generations with process leases.
6. Commit the declaration lock and receipt update. Recovery after a power loss or process termination compares the journal and active map and either completes activation or returns to a verified previous one. If the new binary fails its startup compatibility check, the stable launcher may return to the previous known-good pointer and report the failure; it must not retry a failed or already executed mutating user command.

Self invocations receive a management-process lease tied to the payload generation. Normal completion releases this lease once the frmnt process is known to have exited. Any operation that leaves detached work using a package generation uses independent execution leases. A killed or crashed launcher before positive exit evidence leaves a conservative retained reservation. GC cannot remove an in-use self executable, a pending transaction, the stable launcher or the last verified rollback candidate. Keep state schema changes backward compatible between adjacent supported updates. If a migration cannot be reversed, document the compatibility boundary and disallow rollback across it until an explicit recovery procedure can preserve current user state. Never silently restore an older database over newer user actions.

### Rollback

`frmnt self rollback` lists verified retained releases and switches to one after checking current state/launcher compatibility and explicit confirmation. An explicit rollback can select a lower release sequence. Record the chosen version as an exact self pin in the companion and lock, so the next ordinary apply/upgrade does not undo the user's rollback. A later `frmnt self upgrade --latest` resumes automatic updates deliberately. If no valid rollback exists, run a verified standalone bootstrap to repair the activation. Do not execute an unverified old payload discovered on disk.

## 8. Self-removal edge cases

**Invariant:** An ordinary package reconciliation, collection or uninstall request must never remove the manager responsible for executing it. Self lifecycle is different from ordinary tools, even though the download/store mechanisms are shared.

| Scenario | Expected handling |
| --- | --- |
| The self declaration is removed from the companion | `plan`, `apply`, `gc`, `apply --prune` report the managed self package as protected and recommend `frmnt self uninstall`. No executable, launcher or self receipt is removed |
| `frmnt uninstall --github amanse/frmnt` | Reject and direct the user to the explicit self command, without editing the declaration |
| `frmnt gc --projects` / `--cache` / `--yes` | Self and last-known-good generations remain protected. Cache cleanup may discard unreferenced ordinary archives, but retain recovery artifacts required by policy |
| Concurrent normal `frmnt` invocation during self-upgrade | The in-flight invocation uses its immutable old generation. New invocations select the updated one after activation. Serialize overlapping state mutations and keep every leased generation |
| Another process is running frmnt during explicit uninstall | Report active/unknown self leases and refuse deactivation until other management invocations finish. The invocation performing the uninstall is allowed to finish using its preserved generation |
| Self-upgrade interrupted before activation | Old launcher and active map remain runnable; staged/recovery state can be resumed or collected only when owned |
| Interrupted after activation but before lock/state commit | Recovery journal validates the new payload and old recovery candidate, completing or reverting the pointer without deleting either prematurely |
| Bad or incompatible self release | Do not activate. Preserve existing version and report signature, compatibility or smoke-test error. No retry loop |
| GitHub offline, credentials revoked or private release deleted | Keep current binary, lock and recovery versions usable. Offline reinstall can use locally verified artifacts |
| Native Brew/Malt self installation | Identify the actual native owner by receipt and physical executable identity. Feed that root into native planner protection whenever it is the active management executable or a verified frmnt shim targets it. Block uncertain removal/upgrade. Migration first verifies an independent GitHub installation and then allows removal of the obsolete native package only from the new invocation, with normal explicit native removal checks |
| Existing unrelated `frmnt` binary/symlink or Brew/Malt shim | Do not overwrite, delete or rewrite it. Report PATH conflicts and offer deliberate stable PATH setup or exact verified frmnt-owned shim migration |
| `frmnt` from a developer build or renamed copy | Use the absolute running executable's identity; name alone grants no ownership or removal permission. Installation into the private release store is separate |
| User explicitly wants to stop using frmnt | `frmnt self uninstall` previews and confirms deactivation, removes the declaration and owned command export, removes only verified frmnt-owned shim links targeting that installation after explicit listing, and leaves user configuration, history and project manifests intact |
| Other GitHub release packages still exist when self is removed | Show the dependent launcher/store and installed packages. Require an explicit choice to retain their runnable standalone launcher and payloads (`--keep-packages`), or uninstall eligible release packages first. The launcher can continue reading local activations without the frmnt manager. Existing live/retained leases block physical package cleanup |
| User wants complete deletion of inactive frmnt data | `frmnt self purge` is a separate action run from an independently verified bootstrap or recovery copy outside the target root; show exact directories and separately confirm any state/config deletion. Refuse while relevant active or unknown process leases remain. Never delete the selected native backend, its shim, the user's Brewfile or unrelated data |
| Installed self is damaged and no standard CLI can launch | Standalone signed bootstrap has a narrowly scoped repair command. It validates the marker and recovery receipt, repairs an owned activation/link, and reports unknown data rather than overwriting it |

The normal self-uninstall removes frmnt from its managed PATH directory and records the end of active ownership. It intentionally preserves one inactive recovery generation so the currently running process and a recovery command remain possible. After the command exits, the user can invoke the reported recovery path with a verified external bootstrap if they want to purge that installation completely. No detached permanent cleanup daemon is needed. A purge must never need to delete the executable that is running the purge operation.

Pre-existing frmnt-generated shell shims currently embed an executable path. New installations use the stable launcher path. An explicitly requested migration verifies the exact old shim content before replacing it and never changes Malt's alias, function or shim. For an existing native-installed frmnt, a root identity from the native backend must protect the running executable in the same way the optional ecosystem manager protects its required providers. If ownership cannot be established while the current executable lies in a native prefix, any potentially affected native removal stays blocked.

## 9. Execution scenarios and failure policy

| Scenario | Expected behavior |
| --- | --- |
| Manifest unchanged; lock exists; package intact | No GitHub network call needed to reconcile installed membership |
| Missing package with a locked asset and verified cache blob | Install offline from cache after repeating checksum and archive validation |
| Asset name changes on a new release | Show unresolved candidate and ask for an explicitly revised recipe. Keep previous version active |
| Wrong platform, archive format or bin path | Fail before activation and do not edit ownership |
| Release moved, renamed or replaced | Check numeric repo and asset identity, reject mismatch and present source migration/review |
| Download interrupted or checksum mismatch | Discard unverified staging bytes, preserve current state and allow safe retry |
| Disk full at any staging/journal step | Report precise failed phase, keep previous activation and verified owned content |
| Another application owns the same exported command | Conflict displayed in plan; no replacement of native or unrelated files |
| Manual deletion or tampering of installed payload | Inventory reports unverified/damaged. Retry from verified archive or fail without adopting the tampered files |
| Multiple exports from one archive | Validate all exports as one activation. Partial install cannot publish a subset |
| Project asks for two distinct versions of one repo | Same-project conflict, distinct projects can use separate activations and leases |
| Project is deleted or temporarily inaccessible | Preserve last known project protection until explicit unregister or safe project GC policy applies |
| User switches backend from Malt to Brew | Same global release inventory and self package. No reinstall, duplication or cross-native cleanup |
| Native Brew or Malt is unavailable | Release-only operations and self management continue using local release state and GitHub |
| Cache GC overlaps a download, install or launch | Ordered scope locks and prepared transactions protect referenced digests and versions |
| Regular `frmnt upgrade` mixes native, release and self actions | Preflight planned actions, return explicit per-scope result, and activate self last after other changes commit |

## 10. Small, independently reviewable implementation phases

Each phase has bounded file ownership, fixture tests and a specific review gate. Implement in isolated worktrees, merging sequentially after contracts are stable. Phases 1–3 can be developed in parallel once Phase 0 fixes their interfaces. Review sessions must be fresh and strict, especially for archive extraction, deletion boundaries and self lifecycle.

| Phase | Implementation | Acceptance gate |
| --- | --- | --- |
| 0. Contracts and fixture inputs | Freeze syntax, typed recipe/lock schema, state scope IDs, download interface, release signing contract and storage/launcher protocol; map current native protection paths | Documented interfaces and example fixture records. No package mutation |
| 1. Companion parser and edits | `internal/manifest` companion parsing, strict validation, canonical IDs, atomic edits, lock encoding/decoding and config paths | Round-trip byte preservation, Stow symlink case, existing native Bundle compatibility, malformed and duplicate declarations, explicit field validation |
| 2. Release resolver and asset downloader | `internal/githubrelease` HTTP client, stable/exact selection, token providers, digest verification, bounded streaming and cache interface | Fake HTTP fixtures for public/private, redirect credentials, 404/rate limit, asset ambiguity, tampering, cancellation, offline cache and re-uploaded asset |
| 3. Safe archive materialization | `internal/releasestore/archive` raw/tar.gz/zip extraction and export validation | Adversarial archive tests for traversal, symlink/hardlink, special files, malformed zip, bombs, overlap/case and Unicode aliases, wrong platform and size |
| 4. Store inventory and activation | `internal/releasestore`, state scope/journal, owned versions/receipts, atomic activation and stable launcher/lease protocol | Crash injection at every commit boundary, concurrent activation/launch/GC, foreign file and symlink protection, no deletion under uncertain state |
| 5. Global CLI integration | `internal/releaseengine`, CLI flags, release-only and combined plan/apply/install/uninstall/upgrade/pin/list/status/GC, one JSON result and progress | End-to-end fake release flow with both native backends and neither, verified global install without native mutation, deterministic apply, version update, cleanup of removed declaration, multi-scope JSON, read-only dry runs |
| 6. Self-management | `internal/selfmanage`, signed release manifest verification, self install/status/upgrade/rollback/uninstall/repair; native owner roots and shim migration | Fake versioned executables + signed fixtures; unsigned or wrong repo rejected, safe bootstrap, old process survives upgrade, self GC and native prune blocked, failed update rollback, safe explicit self deactivation and external purge |
| 7. Project and transient release packages | Project companion claims, per-project activation, `x --github`, cached and ephemeral execution, promotion and generation-aware leases | Two projects pin different versions, concurrent runs, background descendants, temporary cleanup after proven exit, project GC can't remove global/self packages |
| 8. Release engineering and integration | Automated arm64 build, sign release manifest, create archive and checksums, record deployment target, release docs | Clean-machine bootstrap and next-version upgrade on disposable macOS using real authenticated/public GitHub test repo and native Brew/Malt fixtures; verify current shim and Brewfiles; simulate interrupted update and self-uninstall/reinstall |

**Initial delivery target:** phases 0–6 make direct GitHub packages and self-management usable. Phase 7 extends the feature to project environments and one-off tools. Phase 8 is the release gate for distributing a self-manageable version with real release signatures and tested integration.

### Foundation checkpoint

Phases 0–3 and the immutable staging portion of phase 4 are implemented on the foundation branch. They include literal companion parsing and guarded lock edits, repository/release/asset identity and digest checks, bounded archive extraction, verified archive reuse, physical store validation and per-file/directory receipts. Two independent reviews exercised writable-directory, case-alias, conflicting-export, locked metadata and crash-retry boundaries. The generic recipe currently rejects the official frmnt package and its reserved executable name until signed self-management is implemented.

Activation maps, launchers, generation leases, transactional manifest/lock publication, release CLI routing and self-management are remaining work. There is no user-facing GitHub install command in this milestone, and no staged payload is treated as an active installation. Phase 4 must complete its activation and recovery contract before phase 5 exposes package-changing commands.

## 11. Release gate checklist

- Every safety-sensitive operation uses test roots and injected runners in unit tests; no real package changes or network from unit tests. Run `go test -race -count=1 -mod=readonly ./...`, `go vet`, narrow-terminal and noninteractive tests.
- Check fresh and pre-existing release roots, filesystem aliases (including case-insensitive APFS), symlinked manifest targets, corrupt state, duplicate identities, pid reuse, foreground/background and concurrent invocations.
- Test mixed native/global release operations and standalone self management on disposable macOS. Repeat on oldest intended deployment target and current target. Inspect effective PATH and both native prefixes before and after.
- Verify `frmnt self install`, `self upgrade`, rollback, normal apply/GC protection and explicit self uninstall with a previously installed Malt shim and a native-owned frmnt test formula. No user package store or dotfiles are modified in development.
- Verify release signature and archive bytes from the exact tag, reproduce download through the private-repo credential path, and simulate unavailable metadata and removed releases. Confirm diagnostics never reveal access tokens or pre-signed asset URLs.
- Describe unsupported behaviors and recovery workflows concisely in README. Provide the one-time bootstrap command, then show frmnt-managed install and upgrade commands. A native tap remains an optional distribution mechanism after this work, with self-management through GitHub releases as the recommended frmnt-native path.

## 12. References

- [GitHub REST API for releases](https://docs.github.com/en/rest/releases/releases) — latest/exact-tag resolution, release metadata and private access.
- [GitHub REST API for release assets](https://docs.github.com/en/rest/releases/assets) — uploaded asset metadata, digests and authenticated binary downloads.
- [GitHub REST API rate limits](https://docs.github.com/en/rest/using-the-rest-api/rate-limits-for-the-rest-api) — bounded requests and conditional caching.
- [GitHub build artifact attestations](https://docs.github.com/en/actions/how-tos/secure-your-work/use-artifact-attestations/use-artifact-attestations) — optional verifiable build provenance.
- [frmnt implementation plan](EXECUTION-PLAN.md) — current native ownership, verification, lease and shim contracts.
- [frmnt Homebrew packaging plan](HOMEBREW-PACKAGING.md) — optional native distribution alternative.

## Implementation checkpoint, 22 December 2026

Version 0.2.0 introduced the companion and lock, authenticated GitHub resolution, safe archive inspection, immutable staging, atomic activation, generation leases, project-specific stores, direct execution, and signed self install/upgrade/rollback/uninstall. Version 0.2.1 added the POSIX installer and made the interactive package browser the default command. Version 0.2.2 independently verifies the signed bootstrap before execution, includes the redesigned package browser, and opens the system Brewfile directory with `frmnt edit`. The stable launcher uses the same frmnt executable in a separate launcher mode, and a signed self candidate can atomically exchange the earlier launcher directory. The explicit recipe path works in noninteractive environments; an interactive install can select an uploaded asset and verified executable member. Exact version pins are expressed in the companion. The store retains referenced archive cache blobs and self recovery generations. Explicit archive GC reclaims unreferenced verified cache entries. An external bootstrap can purge inactive self recovery payloads and cache, preserving replay protection and unrelated user state. Official release proofs are signed using the production key. See [the signing and release procedure](SELF-RELEASE.md).
