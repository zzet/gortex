# Upgrading to v0.64.13

## A repository's own workspace / project name

- **A repository can no longer join a workspace or project that another
  repository already uses.** Names a repository sets in its own `.gortex.yaml`
  (`workspace:`, `project:`) are honoured only while no other tracked repository
  holds them; otherwise the repository gets its default name and the daemon logs
  one warning. A repository's own default name outranks an earlier repo-local
  claim. Only your config (`workspace:` / `project:` on a `repos` entry in
  `~/.gortex/config.yaml`) can place two repositories in one workspace. Linked
  worktrees of one git repository share their canonical checkout's claim.
- **Existing setups are grandfathered once.** On the first start, repos that
  already share a repo-local name, and repos that declare `cross_workspace_deps`
  in their own `.gortex.yaml`, have those written into their entries in
  `~/.gortex/config.yaml`, with one info line listing what was pinned. The config
  is rewritten only when something was pinned; completion is recorded in a
  separate marker file next to the config (`.repo-slug-pinning.done`). If the config cannot be
  written the daemon logs a warning, keeps the pins for the run and tries again
  next start; no entry is dropped.
- **The migration runs at daemon start.** A one-shot run before the first daemon
  start may still see second claimants until then.
- **Remote-hosted workspace names are operator-owned.** A repo-local claim of a
  workspace that a configured remote server hosts is refused (one warning); the
  migration pins existing claims of those names so routing keeps working.
- **Routing to a remote server follows operator-assigned names only.** A session
  is routed to a configured remote when its repository's workspace was assigned
  in your config; a `workspace:` a repository writes in its own `.gortex.yaml`
  no longer selects a remote, and a name that only a remote's roster knows is
  not claimable. Names listed in `servers.toml` `workspaces` that repos already
  claimed are pinned for you on the first start. To route a repo to a remote
  workspace, assign it in your config:
  `gortex workspace set <repo> <workspace> --global`.
- **`cross_workspace_deps` are operator-only.** Declare them on the repo's
  entry in `~/.gortex/config.yaml`; a block in the repo's own `.gortex.yaml` is
  ignored with one warning. `gortex workspace deps` still edits the repo file, so
  its changes do not take effect until moved to your config.
- **Names are validated.** A repo-local name may use Unicode letters and digits,
  spaces, `.`, `_` and `-`, up to 64 characters; anything else is ignored with a
  warning.
- **Remote routing** follows the workspace the daemon granted the working
  directory's repository, not the raw `.gortex.yaml` text.

## Redaction

- A URL password (`scheme://user:pass@host`) is withheld from every file a read
  tool serves. Config files use the broad pattern; other files use a narrower
  one that leaves URLs like `http://host:8080/x@y` alone.

## Guidance text

- Repository, directory and symbol names are rendered as one bounded, inert line
  wherever they appear in initialize instructions, hook output and localization
  text, and suggested shell commands quote every path.
