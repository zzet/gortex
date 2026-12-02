# Git worktrees

How Gortex serves Git worktrees, and the recommended pattern for creating,
verifying and recovering them. The freshness and view-selection contract for
reads and writes inside a worktree lives in `gortex guide views`; this page is
the operational side.

## The model

- A **family** is every checkout that shares one Git common dir.
- The family has one **primary corpus**. It should be the trunk
  (default-branch) checkout.
- Every other linked worktree is an **automatic checkout** composed over the
  primary. It needs no `track`: `gortex track <linked-worktree>` warns and
  returns without a config change or track request. To intentionally build a
  separate graph, `gortex track --as-worktree <path>` creates a **dedicated
  corpus** — a full duplicate index, named `<family-base>@<admin-name>` from
  the Git worktree metadata.
- Agent sessions bind to a checkout at start (the session CWD). An existing
  session keeps its binding when another worktree is created; to use the new
  worktree, start a new session in it or select its view explicitly with
  `view:{kind:"worktree",path:"/absolute/path/to/worktree"}`. Do not track or
  restart the daemon to make a worktree visible.

## Recommended setup for a new worktree

```sh
git worktree add -b "$branch" "$dest"
# ...project setup (copy env files, install deps)...
if command -v gortex >/dev/null; then
  gortex repos reconcile "$dest" --index "$trunk" >/dev/null || true
  gortex repos explain-view "$dest" --index "$trunk" | sed -n '2p;4p;5p' || true
  echo "Gortex: start a new agent session in $dest; sessions bind to a checkout at start."
fi
```

- `--index` must name a tracked checkout, for example the trunk worktree.
  `--index "$dest"` fails with "has not bound the worktree ... to a view",
  because the new worktree is not tracked.
- The script never runs `track`, `untrack`, `set-primary`, `forget`, or a
  daemon restart.

## Verify

`gortex repos explain-view <worktree> --index <trunk>` shows:

- `checkout: <admin-name> (<checkout-id>)  automatic/checkout_ready`;
- `answers from:` the trunk corpus (its repo prefix and graph id);
- `route: ... active ... ready=true`;
- `composed: true`.

`gortex repos families --index <trunk>` lists the trunk corpus as the family's
primary.

## Recover

- **Wrong primary:** `gortex repos set-primary <trunk>` previews the move (the
  incumbent, the family's epoch, whether the move would be accepted, and every
  automatic checkout that has to rebuild its layers); rerun with `--confirm`
  to apply it.
- **Dedicated duplicate graphs:** `gortex untrack <worktree>` for each one.
  When the family can still serve the checkout, `untrack` demotes it into the
  family's automatic lane outright. A plan that would remove rows — a primary
  corpus with everything composed over it, or a checkout with nowhere to be
  demoted to — is previewed instead and runs only with `--confirm`.
  `gortex repos forget <path|prefix>` is the deliberate removal: it never
  demotes, and also previews without `--confirm`.
- **Agent session refused after any mode change** (`repository not tracked`,
  or a stale mutation view): start a new session. Sessions bind to a checkout
  at start.
- **A read reporting the route still rebuilding right after a write:** the
  route rebuilds after every write. Check the write's receipt with the
  `mutation_status` tool (pass its `mutation_id`) and retry the read.

## Bare repositories

In the common layout `git clone --bare <url> repo/.git` with worktrees
`repo/main`, `repo/<branch>`, running `gortex init`, `gortex track` or
`gortex mcp --index` in `repo/` acts on the worktree that has the
repository's HEAD branch checked out. See [cli.md](cli.md) for the full
mapping rules.

## See also

- [cli.md](cli.md) — `gortex track` / `untrack` / `repos` command reference
- [multi-repo.md](multi-repo.md) — workspace slugs and cross-repo graphs
- `gortex guide views` — freshness, exactness and view-selection contract
