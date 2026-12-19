# frmnt implementation

Follow docs/EXECUTION-PLAN.md and your assigned phase. Review gates are automated: independently review, test, and merge implementation branches when the checks pass. Do not activate a shim or mutate the user’s real package store during development.

- Apple Silicon macOS is the supported runtime. Go 1.26.8. Tests run with a project-local toolchain and caches when available.
- Keep each backend isolated by executable and prefix. No PATH-based `brew` dispatch and no native escape hatch. Never modify Malt's existing shim or user shell config.
- Use only read-only native observations against the real machine; test mutations through fake runners or isolated fixtures. Never install/uninstall real packages, edit user manifests, change trust, or mutate the user's package state during development. No network from unit tests.
- Use standard Go formatting and tests. Preserve unknown dependency information explicitly. Never treat failed or malformed observations as an empty inventory.
- Author only the assigned files. Keep APIs in internal/model stable across review branches. No global installs or pushes.
