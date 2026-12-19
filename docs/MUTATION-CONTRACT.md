# Typed mutation backend contract

Implement `internal/backend/mutate`, no package changes during development. Use fake model.Runner. Explicit absolute backend execs and config prefix, Malt env includes absolute native brew path, no unknown native command delegation. This is the only production-native mutation adapter used by reconcile.

```go
type Adapter struct { Config config.Config; Runner model.Runner }
type Options struct { AllowSource bool; Temporary bool; Trusted bool; TapURL string }
func (a Adapter) Install(ctx context.Context,id model.ID,o Options) error
func (a Adapter) Remove(ctx context.Context,id model.ID) error
func (a Adapter) Upgrade(ctx context.Context,id model.ID,allowSource bool) error
func (a Adapter) Update(ctx context.Context) error
func (a Adapter) CleanCache(ctx context.Context) error
```

Strict kind-aware IDs, no option/argument injection. Native brew typed `install --formula|--cask`, `uninstall`, `tap`/`untap`, `upgrade`, `update`, `cleanup --prune=30` (only when orchestrator proves no active leases). Set HOMEBREW_NO_INSTALL_CLEANUP, HOMEBREW_NO_AUTOREMOVE, HOMEBREW_NO_INSTALL_UPGRADE for managed install; keep native dependency checks. Native cleanup must not invoke autoremove or zap. Malt supports typed install/uninstall/upgrade, tap/untap, update and `purge --cache=30` (no unused-deps/force/wipe). For Malt removal/upgrade use verified unique native short name if native lookup requires it, never pass a third-party name as untyped option. Temporary root: Homebrew `--skip-link` when installing a new temporary formula; Malt `--isolate-deps` may still link root, document. Homebrew explicit `Trusted` grants narrowly typed trust for matching target; Malt does not delegate trust to brew. TapURL uses backend-supported syntax with literal valid https URL (reject unsupported). Unknown options unsupported by this contract must be rejected by reconcile, not ignored.

Homebrew formula installs/upgrades without AllowSource should verify compatible bottle metadata for target and needed dependency names if possible and pass `--force-bottle` on the requested formula. Determine current arm64 macOS compatibility from `/usr/bin/sw_vers -productVersion` or injectable test result. Fail with actionable allow-source message if bottle evidence unavailable. Native dependency fallback cannot be guaranteed; surface this documented limitation and do not use force to ignore dependents. Malt native installation is bottle-based; never invoke local source or unpinned bypass. Include tests exact native args/env, refusal of malformed IDs/unknown backends, source requirement, failed native calls and no fallback, no force/dependent bypass/broad cleanup.
