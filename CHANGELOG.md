# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added
- **Idle worktrees no longer hold a remote dev database.** `conductor wt gc` drops the `dev_*` database of an idle worktree when it slims it, including worktrees slimmed earlier and ones retire skips for uncommitted work, and it is cloned again (`excludeTables` respected) when a thread wakes, by the SessionStart hook, or with `conductor wt hydrate`. Data written to it is lost, and a branch's unmerged migrations have to be run again
- **`conductor wt gc` releases orphans**: registered worktrees whose directory is gone, T3-hosted or not, lose their remote database and ports and are marked hibernated; hibernated and archived ones lose a database an earlier failed drop left behind. `--dry-run` lists them
- **T3 watcher: PR hold.** Once a worktree's PR is merged or closed (no open one beside it, same source as `conductor wt ls`), `conductor t3 watch` stops its dev server at once and keeps it stopped even while a thread is unsettled. A commit on the branch after the merge, a new or reopened PR, or `conductor t3 dev restart` lifts the hold. It also covers worktrees with no T3 threads, and only ever stops the dev server. Logged once as `<project>/<name>: PR #N merged`, and the stop line names the reason.
- **Worktree lifecycle, phase 1** (`docs/WORKTREE-LIFECYCLE.md`): one inventory of every git worktree on the machine — conductor's, T3's and Claude Code's `.claude/worktrees` — discovered from git itself, with a pure classifier deciding active / slim / retired-candidate / needs-you / untouchable.
  - `conductor wt ls [--all] [--state X] [--json] [--size]`: state, thread, PR, git and idle time per worktree; `--size` measures only bytes not hardlinked elsewhere
  - `conductor wt gc --dry-run [--force] [--only slim|retire]`: the plan a sweep would carry out (executing it is phase 2)
  - `conductor wt pause` / `resume` (pause file `~/.conductor/lifecycle.paused`) and `conductor wt config` for `defaults.lifecycle` / per-project overrides (slimAfter, retireAfter, needsYouAfter, abandonAfter, sweepInterval, slimAllowlist, ignoredArchiveCapMB, keep)
  - Inventory in `~/.conductor/lifecycle.json`, separate from conductor.json: it allocates no ports or databases and the T3 watcher never reads it
  - Graveyard record and `refs/graveyard/<id>` helpers; `wt revive` and `wt hydrate` are registered and report "not implemented yet"
- **Worktree lifecycle, phase 2 — the sweep** (`conductor wt gc` without `--dry-run`): slims idle worktrees (only allowlisted, `git check-ignore`d dirs; node_modules only with a tracked lockfile), snapshots needs-you worktrees into `refs/graveyard/<id>` through a temporary index + `git commit-tree` (branch, index and files untouched, nothing pushed) and tells Hammas once on ntfy with the retire date, and retires merged/closed ones: graveyard ref, small ignored files archived, `record.json` fsynced before `git worktree remove` (never `--force`, never the branch); registered worktrees are hibernated through `ReleaseResources` and keep their entry
  - Every action re-checks fresh facts first; per-item failures never stop the pass; JSONL log in `~/.local/state/conductor/lifecycle.log`; one ntfy summary per pass (low for slim/retire with GB freed, default for new needs-you, high for new failures, nothing on a quiet pass)
  - `--no-notify`; the pause file stops everything and a paused run exits 0
  - `conductor wt schedule install|uninstall|status`: the hourly systemd user timer `conductor-lifecycle.timer` (written, not enabled)
- **Worktree lifecycle, phase 2 — revive and rehydrate**:
  - `conductor wt revive <thread-id|branch|path|record-id> [--no-install] [--dry-run]`: recreates a retired worktree at its original path (branch, or the branch recreated at the recorded HEAD), restores a needs-you snapshot as uncommitted changes (untracked files included) and the archived ignored files, installs dependencies, and re-provisions ports/DB only for conductor-registered worktrees. Idempotent
  - `conductor wt hydrate [path]`: reinstalls dependencies from the tracked lockfile (bun preferred) in a slimmed worktree; a no-op when present, never in a repo root
  - `conductor t3 watch` revives a retired worktree, or rehydrates a slimmed one, when a thread on it unsettles — before it wakes the worktree or starts its dev server. Paths the lifecycle does not know are untouched
  - `conductor wt hooks install|uninstall|status`: a Claude Code SessionStart hook (`conductor wt hydrate --hook`) in `~/.claude/settings.json` (or `--settings` / `$CONDUCTOR_CLAUDE_SETTINGS`), preserving every other key and backing the file up first. Silent when there is nothing to do, never fails a session

### Fixed
- **Remote database drops that failed were forgotten**: `RemoteDropDatabase` now tries up to 3 times, falls back to terminate + `DROP` on servers older than PostgreSQL 13, and `ReleaseResources` returns a `DatabaseDropError` so no caller records a drop that did not happen. The worktree is still released, and `wt gc` retries the database
- **`excludeTables` ignored mixed-case tables**: `FunnelSession` reached `pg_dump` unquoted and was folded to `funnelsession`, so its data was cloned anyway. Names are now quoted for both the remote shell and `pg_dump` (`'public."FunnelSession"'`); quoted names and wildcards pass through. Golden database syncs had the same problem
- **Remote-mode worktrees left on an empty local database**: a worktree was registered with a local `{project}-{port}` name and URL, and only switched to its remote `dev_<city>` database if the remote clone succeeded. When the clone failed (e.g. `database "dev_<city>" already exists`), the setup script got the local URL while the clone had gone to the remote host, so the app saw an empty local database.
  - Remote-mode worktrees now record their `dev_<city>` name and remote URL at registration, so they point at the remote host even when a clone fails; provision and wake also move a worktree carrying another name back onto its own remote database
  - The remote clone drops any database already under the target name (`WITH (FORCE)`) before creating it, so a half-finished earlier clone no longer blocks every retry; it refuses to clone into the source database's name
  - `conductor database reinstantiate` (CLI and TUI) clones into the worktree's own remote database and records it, instead of cloning whatever name the worktree carried onto the remote host
- **Archiving left remote dev databases behind**: releasing a worktree dropped only the database name it recorded, so a remote-mode worktree carrying a local `{project}-{port}` name kept its real `dev_<city>` database on the shared server forever (24 such orphans, ~17 GB). The dev server was also killed *after* the drop, so its connection pool reconnected between terminate and `DROP` and the drop failed silently.
  - Release now stops the tunnel and dev window first, then drops the worktree's own `dev_<city>` database (and a recorded local name too), never a name another live worktree records
  - Remote drops use `DROP DATABASE … WITH (FORCE)`, and failures are printed instead of swallowed
- **CI and auto-release were failing on every push**: two updater checks assumed Linux refuses writes to a running binary (ETXTBSY), which newer kernels on GitHub's runners no longer do. They now skip there, so releases are cut again (none since v1.8.23.0)
- **T3 agents now load the worktree's context file**: conductor wrote `.conductor-context.md` into every T3-hosted worktree, but no agent looked for it. Adopt, provision and wake now also write auto-load shims beside it, without touching tracked files or hiding the repository's own `AGENTS.md`:
  - `CLAUDE.local.md` (Claude Code) imports it with `@.conductor-context.md`; an existing `CLAUDE.local.md` keeps its content and gets a marked block appended
  - `AGENTS.local.md` (dsh) and `.pi/APPEND_SYSTEM.md` (pi) carry it inline, since neither resolves imports; the pi file is skipped when a global `~/.pi/agent/APPEND_SYSTEM.md` exists, which it would replace
  - Codex gets no shim: every per-directory mechanism it has either replaces `AGENTS.md` or edits a tracked file
  - The context file is rewritten on wake, with the new port, before setup starts — and on adopt before provisioning, so the first turn is told to `conductor wait`
  - It now names the database and every port, and is about half as long
  - `conductor t3 context [--all]` rewrites the file and shims for existing T3-hosted worktrees
- **Conductor's files showing in `git status` of linked worktrees**: the exclude entries were written to the per-worktree git dir, which git does not read; they now go to the repository's common `info/exclude`
- **Worktree name collisions across projects**: `conductor worktree create` now excludes city names already used by *any* project's worktrees, not just the current project's. Remote dev databases (`dev_<city>`) live on a shared server, so a name reused by another project caused the remote DB clone to fail with `database "dev_<city>" already exists`. When every city name is taken, a unique suffixed name (`city-2`, `city-3`, …) is generated instead of returning a colliding city.

### Added
- **Herdr Worktree Opener**: `conductor worktree open <name> --herdr` opens a focused Herdr workspace for the worktree
  - `--claude` starts interactive Claude Code, `--dev` starts the project dev server through `conductor run`, and `--prompt` runs Claude Code non-interactively
  - Options can be combined, including a one-shot Claude task alongside the dev-server pane
- **Pluggable Terminal Multiplexer**: Conductor now drives either tmux or [herdr](https://herdr.dev)
  - New `internal/mux` package defines a `Multiplexer` interface; tmux and herdr both implement it
  - Select with `defaults.multiplexer` in `~/.conductor/conductor.json`: `"tmux"`, `"herdr"`, or `"auto"` (default)
  - `auto` picks herdr when conductor is running inside a herdr pane or when tmux is unavailable, tmux otherwise
  - `CONDUCTOR_MUX=herdr` environment variable overrides the config value
  - Under herdr a worktree maps to a herdr *workspace* labelled `project/branch`, with the coding agent pane on the left and the dev server pane on the right — the same layout as tmux
  - Conductor's session tracker (which annotates tmux window names with agent status icons) is skipped under herdr, which detects and renders agent status itself
  - Session state saved for auto-update restarts now records which multiplexer wrote it
- **Codex CLI Agent**: Added OpenAI's Codex CLI as a coding agent option alongside Claude Code and OpenCode
  - Selectable in the "Open with" agent picker (Claude Code / OpenCode / Codex)
  - Launches via `codex` (interactive), seeds tasks as a positional prompt, and uses `codex exec` for one-shot runs
  - System prompt delivered through the worktree context file (same mechanism as OpenCode)
  - Codex tmux sessions detected and labeled by the session scanner
- **Markdown Help Output**: New `conductor help --markdown` flag for AI-friendly documentation
  - Outputs complete CLI reference in markdown format
  - Organized by command category (Core, Project, Worktree, Database, Tunnel, Utilities)
  - Includes environment variables and configuration file references
  - Shows tip for AI tools when running regular `conductor help`
- **Database Lifecycle Documentation**: Comprehensive database sync documentation in README
  - Three-tier architecture diagram (Source → Golden → Worktree)
  - Complete command reference table
  - Table exclusion configuration examples
- **Auto-Release CI Workflow**: Automatic versioning and releases on push to main
  - Calculates version based on date format `YEAR.MONTH.DAY.PATCH`
  - Updates Makefile VERSION automatically
  - Creates git tags and triggers GitHub releases
- **Database Sync Feature**: Clone and sync databases between worktrees
  - New `3` keybind to view database list
  - `S` to sync database from source worktree
  - `F` to force sync (drops and recreates)
  - `I` to reinitialize database
  - `B` to view migration status
  - `l` to view sync logs
  - CLI: `conductor db clone`, `conductor db analyze`, `conductor db list`
- **Database Configuration**: New `database` section in project config
  - Configure source database, naming patterns, and connection settings
  - Support for PostgreSQL database cloning

### Changed
- **Release Documentation**: Updated CLAUDE.md with auto-release workflow instructions
- **Sequential Agent Completion**: A task is only treated as finished once its agent has been observed running at least once, so a slow-to-detect agent is no longer mistaken for an exited one

### Removed
- **Sidebar**: Removed the tmux sidebar pane entirely — the `conductor sidebar` and `conductor sidebar-server` commands, the `internal/sidebarserver` package, the standalone and integrated sidebar TUI modes, the TPM plugin (`conductor.tmux`, `scripts/tmux-plugin/`), and the `defaults.sidebar` config block
  - Agent status is still surfaced through tmux window/tab titles under tmux, and natively by herdr
  - The separate `apps/conductor-tui` Solid app that rendered the sidebar is now unused
- **Missions**: Removed the mission orchestration feature — the `conductor mission` command tree, the `internal/mission` package, the missions TUI view and spec dialog, and the `4` keybinding

### Fixed
- **CI Integration Tests**: Skip integration tests in CI by using `-short` flag (integration tests require network access)
- **Test Fix**: Remove test that requires config file on disk (covered by integration tests)

## [1.1.11.0] - 2026-01-11

### Added
- **Archived Worktrees List View**: New `D` keybind to view archived worktrees and orphaned branches
  - Shows archived worktrees with their dates, log availability, and error status
  - Detects orphaned branches (branches without worktrees)
  - Delete orphaned branches directly from the list
- **Status Message History**: New `H` keybind to view history of all status messages
  - Shows timestamps, message types (info/error/success), and messages
  - Helpful for debugging and tracking what happened during a session
- **Branch Conflict Resolution**: When creating a worktree for a PR whose branch is already checked out elsewhere
  - Shows modal explaining the conflict and where the branch is checked out
  - Offers to create worktree with a renamed branch (e.g., `branch-2`)
  - User can customize the new branch name via text input
- **Config File Watching**: TUI now detects external config file changes and auto-refreshes
  - Useful when multiple conductor instances are running

### Fixed
- **Git Fetch Refspec**: Improved `git fetch` to properly update remote tracking branches using explicit refspec

## [1.1.8.0] - 2026-01-08

### Fixed
- **Worktree State Persistence**: All worktree operations (create, archive, delete) now properly persist to disk via the Store
  - Fixed `wsManager` not having store reference, causing mutations to be lost
  - `PrepareWorktree` now uses store for port allocation and worktree creation
  - `ArchiveWorktree` now uses store for port freeing
  - `SyncWorktrees` now uses store for removing stale worktrees
- **Project Detection for Worktrees**: `conductor run` now works correctly inside worktrees that are outside the main project directory
  - Added prefix check in `DetectProject()` to match worktree paths before walking up directory tree
- **TUI Config Staleness**: `refreshWorktreeList()` now reloads config from disk to show latest persisted state
  - Fixes stale state display after archive/delete operations
  - Pressing 'r' to refresh now shows updated worktree status

## [1.1.7.0] - 2026-01-07

### Fixed
- **Archived Worktree Logs**: Setup logs are now shown by default when viewing logs for archived worktrees (previously showed empty archive logs)
- **Worktree Deletion Persistence**: Deleting an archived worktree now properly persists to disk (previously only deleted in memory)
- **PR Refresh After Deletion**: Refreshing PRs after deleting an archived worktree now correctly creates a new worktree for the same branch
- **GitHub API Update Check**: Added proper User-Agent header to GitHub API requests for update checks

### Added
- **Log Type Toggle**: Press `t` in logs view to toggle between setup and archive logs for archived worktrees

## [1.1.5.0] - 2026-01-05

### Added
- **Store-Based State Management**: New centralized store pattern for all configuration state (`internal/store/`)
  - Thread-safe RWMutex-based concurrency - multiple readers, exclusive writers
  - Auto-persistence with 100ms debouncing to batch rapid mutations
  - Copy-on-read semantics - all getters return deep copies to prevent external mutations
  - Exponential backoff retry logic (up to 3 retries) for transient save failures
  - Clean API for projects, worktrees, ports, tunnels, and settings
  - Batch mutation support for atomic multi-field updates
  - Recovery helpers for interrupted worktrees and stale tunnels

### Changed
- All CLI commands and TUI now use the centralized Store instead of direct config manipulation
- Worktree setup status updates now go through Store for proper persistence
- Improved code organization with separate reader and mutation files

## [1.1.4.0] - 2026-01-04

### Changed
- **Simplified Named Tunnel Authentication**: Named tunnels now use `cloudflared tunnel login` instead of manual API token setup
  - No more manual API token, account ID, or zone ID configuration
  - Uses existing cloudflared authentication from `~/.cloudflared/cert.pem`
  - Just run `cloudflared tunnel login` once and configure your domain
  - TUI tunnel modal now shows authentication status and helpful hints
  - Deprecated `cloudflareToken`, `accountId`, `zoneId` config fields (kept for backwards compatibility)

### Added
- **Tunnel Package Tests**: Comprehensive test coverage for the tunnel package
  - Tests for tunnel config (ingress rules, hostname generation)
  - Tests for PID file operations and process management
  - Tests for cloudflared CLI wrapper (CI-safe with skip when not installed)
  - Tests for tunnel manager helper functions

## [1.1.3.0] - 2026-01-03

### Added
- **Cloudflare Tunnel Support**: Expose worktree dev servers to the internet via Cloudflare tunnels
  - **Quick tunnels**: Random `*.trycloudflare.com` URLs with no setup required
  - **Named tunnels**: Custom domains like `tokyo-3100.yourdomain.com` via Cloudflare API
  - New `T` keybind in TUI to toggle tunnel for selected worktree
  - New `y` keybind to copy tunnel URL to clipboard
  - Tunnel URL displayed in worktrees table
  - Tunnel state persists across TUI restarts via PID files
  - Automatic tunnel cleanup when archiving worktrees
  - New CLI commands: `conductor tunnel start|stop|list|status|logs|setup`
  - Environment variables injected into scripts: `CONDUCTOR_TUNNEL_URL`, `CONDUCTOR_TUNNEL_PORT`, `CONDUCTOR_TUNNEL_MODE`

## [0.12.25.7] - 2025-12-25

### Added
- **Create worktree from PR**: Create a worktree directly from any PR in the PR list view
  - New `w` keybinding in PR view to create a worktree for the selected PR's branch
  - New `WORKTREE` column in PR table showing existing worktree names for each PR's branch
  - Automatically navigates back to worktrees view after creation
  - Shows helpful message if worktree already exists for the branch

## [0.12.25.6] - 2025-12-25

### Fixed
- **Nil pointer crash fix**: Prevent panic when worktree is deleted in background but view tries to access it before the list is refreshed

## [0.12.25.5] - 2025-12-25

### Added
- **Git status indicators in worktree table**: Quickly see if a worktree is ready to be archived
  - `[dirty]` tag (yellow) - Shows when worktree has uncommitted changes
  - `[behind N]` tag (blue) - Shows when worktree is N commits behind main/master branch
  - Status is fetched asynchronously when entering a project and on refresh ('r')
  - Clean worktrees with no tags are ready to archive

## [0.12.25.4] - 2025-12-25

### Fixed
- **Navigation cursor preservation**: Cursor position now preserved when navigating back from child views
  - Pressing Escape in worktrees view returns to the same project in the projects list
  - Pressing Escape in PRs view returns to the same worktree
  - Pressing Escape in logs view returns to the same worktree

## [0.12.25.3] - 2025-12-25

### Fixed
- **Worktree branch creation**: Worktrees now correctly checkout the specified remote branch instead of always using the default branch (main/master)
  - When creating a worktree for an existing remote branch, it now fetches and bases the worktree on `origin/<branch>`
  - Falls back to default branch only when the specified branch doesn't exist on the remote

## [0.12.25.2] - 2025-12-25

### Added
- **Auto-update system**: Conductor now automatically checks for and installs updates
  - Checks for updates on TUI startup and every 6 hours while running
  - New `conductor update` command to manually check and install updates
  - New `conductor update --check` to check without installing
  - New `conductor migrate` command to move installation to user directory for auto-updates
  - Configurable via `~/.conductor/conductor.json` (autoCheck, autoDownload, notifyInTUI)
  - Downloads from GitHub Releases for seamless updates

### Changed
- Installation now defaults to `~/.local/bin` to support auto-updates without sudo
- Fixed GitHub API URL to point to correct repository (KudcraftsHQ/conductor)

## [0.12.25.1] - 2025-12-25

### Added
- **Auto-setup for Claude PRs**: Automatically create worktrees for GitHub PRs with `claude/*` branch prefix
  - New `conductor pr auto-setup [project]` CLI command
  - New `A` keybinding in TUI to trigger auto-setup from worktrees view
  - Fetches open PRs via `gh` CLI and creates worktrees with setup scripts
  - Skips PRs that already have worktrees
  - Periodic background scanning every 30 seconds while TUI is running
- **Retry failed setups**: New `R` keybinding to retry failed worktree setups

### Fixed
- **Worktree status persistence**: `SetupStatus` and `ArchiveStatus` are now persisted to JSON, so failed worktrees remain marked as failed after restarting Conductor

## [0.12.24] - 2024-12-24

### Added
- **GitHub PR Integration**: View pull requests for worktree branches via `gh` CLI
  - New `m` keybinding in TUI to view merge requests/PRs
  - Automatic GitHub owner/repo detection from git remote
  - PR state display (open, closed, merged, draft)
- **Tmux Integration**: TUI now runs within tmux sessions
  - Automatic tmux session management
  - Dependency check for tmux on startup
- **New TUI Keybindings**:
  - `c` - Create worktree
  - `a` - Archive worktree
  - `t` - Open in terminal
  - `m` - View merge requests/PRs
  - `p` - View ports
  - `r` / `Ctrl+R` - Refresh
  - `/` - Filter
  - `C` (uppercase) - Open in Cursor
  - `V` (uppercase) - Open in VS Code
- **Modal Overlay System**: Improved dialogs for create, delete, and help views
- **GitHub Actions**: CI and release workflows

### Changed
- Updated README with accurate keybindings and requirements
- Improved TUI navigation and status display
- Enhanced worktree status tracking

### Fixed
- All lint issues resolved
- Added pre-commit hook for code quality

## [0.1.0] - 2024-12-20

### Added
- Initial release
- Git worktree management with automatic port allocation
- Interactive TUI with Bubble Tea
- CLI commands for project, worktree, and port management
- Setup/run/archive script execution with environment injection
- IDE integration (Cursor, VS Code, Zed)
- Terminal integration (iTerm2, Terminal.app, WezTerm)
- City-based worktree naming (Tokyo, Paris, London, etc.)
- Port range configuration (default: 3100-3999)
- Labeled port support for multi-port setups
