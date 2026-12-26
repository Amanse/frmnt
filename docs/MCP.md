# Use frmnt from an MCP client

`frmnt mcp` serves local package tools over stdio. A server process is bound to the system Brewfile or to one registered project. The MCP client can configure both as separate servers.

## Connect a client

Use an absolute path to a frmnt binary built with MCP support. In Codex, add the following entries to your MCP configuration. Replace both example paths with your own. [Codex MCP configuration](https://learn.chatgpt.com/docs/extend/mcp?surface=cli)

```toml
[mcp_servers.frmnt_project]
command = "/absolute/path/to/frmnt"
args = ["mcp", "--project-root", "/absolute/path/to/project"]

[mcp_servers.frmnt_system]
command = "/absolute/path/to/frmnt"
args = ["mcp", "--system"]
```

Register the project first with `frmnt project add /absolute/path/to/project`. The configured system Brewfile and backend come from frmnt's existing settings. If you use an alternate user configuration, append `--config` and its absolute path to the launch arguments. A project with an ephemeral store can list declarations and search for tools. Its installed inventory is unavailable because the store exists only during CLI execution.

Clients discover these tool suffixes under `frmnt_project_` or `frmnt_system_`.

| Tool | What it does |
| --- | --- |
| `search_packages` | Search formulae or system casks by name. |
| `package_info` | Read a formula or cask's metadata, declaration status, and observed versions. |
| `list_packages` | List declarations, installed packages, or drift. A project's installed list is limited to its declared roots and known dependencies. |
| `status` | Inspect the selected manifest, store, and verification status. |
| `add_packages` / `remove_packages` | Preview a batch of declaration changes and resulting installs, removals, or retentions. |
| `operation_status` | Inspect a recorded change to this Brewfile, including confirmed work from a partial failure. |
| `apply_changes` | Ask for approval and apply one preview. This tool is visible only in a write-enabled profile. |

Package requests use a kind and canonical name, for example `{"kind":"formula","name":"ripgrep"}`. Search and list accept a limit and a cursor. A cursor becomes stale if the underlying result changes. Malt inventory comes from the selected Malt prefix. Catalog search and metadata use Malt's upstream public Homebrew catalog, which covers official packages and avoids opening Malt's installed database. Installed third-party packages still appear in inventory.

## Approve a package change

Read access and previews are enabled by default. To enable changes, append `--allow-project-write` to the project server arguments or `--allow-system-write` to the system server arguments. Initialize the dedicated project store separately with `frmnt store init` before enabling project writes. The system and project profiles confer write access independently.

An add or remove preview presents the affected declarations, package identities, known dependency names, and any packages that will remain installed. A write-enabled server issues a plan ID. Calling `apply_changes` asks for confirmation through the client's MCP form. The client must present the review to a person. A client without form approval can use previews and the normal frmnt CLI for changes. The server rechecks the scope and effects after approval. A stale or blocked preview requires another review.

When a batch reports a partial failure, use the returned operation ID with `operation_status`. An interrupted operation can leave the Brewfile updated while some native actions remain incomplete. A live writer may temporarily make the journal unavailable. Use fresh status after the writer exits to establish what is installed. Repeating an approved request retrieves its recorded result when available.

Project writes support native formulae in the dedicated frmnt store. System writes support official formula and cask installs when recipe and dependency evidence is available, and scoped removals when the existing reconciler can verify them. Shared project roots, active leases, incomplete receipts, and dependencies can retain or block packages. Approved Malt installs use a private temporary cache so the package manager fetches current recipe metadata. Homebrew tap-qualified uninstalls, third-party installs, source builds, and installs using custom mirrors or offline metadata require the CLI. GitHub release packages, broad GC, and command execution are outside the MCP tool set.

Tests use the official Go MCP client and disposable package-store fixtures. A live Apple Silicon test used a temporary Brewfile to decline an Obsidian install, then approve and verify its Homebrew install and uninstall. The package inventory, user Brewfiles, and existing Obsidian data matched the baseline afterward. Native Malt writes and approval dialogs in a production MCP client still need separate validation.
