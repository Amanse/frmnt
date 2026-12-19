# frmnt implementation

Follow docs/EXECUTION-PLAN.md and your assigned phase. Review gates are explicit: do not merge review branches, move to later phases, or activate a shim before the user approves.

- Apple Silicon macOS is the supported runtime. Go 1.26.8. Tests run with a project-local toolchain and caches when available.
- Keep each backend isolated by executable and prefix. No PATH-based `brew` dispatch and no native escape hatch. Never modify Malt's existing shim or user shell config.
- Early phases must perform only read-only native observations through explicit absolute executable paths and fake runners. Never install/uninstall packages, edit manifests outside test temp directories, change trust, or mutate the user's package state. No network from unit tests.
- Use standard Go formatting and tests. Preserve unknown dependency information explicitly. Never treat failed or malformed observations as an empty inventory.
- Author only the assigned files. Keep APIs in internal/model stable across review branches. No global installs or pushes.
