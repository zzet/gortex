# Git worktrees

How Gortex serves Git worktrees, and the recommended pattern for creating,
verifying and recovering them. The freshness and view-selection contract for
reads and writes inside a worktree lives in `gortex guide views`; this page is
the operational side.

## The model

- A **family** is every checkout that shares one Git common dir.
- The family has one **primary corpus**. It should be the trunk
  (default-branch) checkout.
- After a family is registered, its other linked worktrees are **automatic
  checkouts** by default. They compose over the primary and need no `track`.
  Plain `gortex track <linked-worktree>` warns and returns without changing
  tracking. To build a **dedicated corpus** for a linked checkout, use
  `gortex track --as-worktree <path>`. The default name for that corpus is
  derived from `<family-base>@<admin-name>` using Git worktree metadata.
- Agent sessions bind to a checkout at start (the session CWD). An existing
  session keeps its binding when another worktree is created; to use the new
  worktree, start a new session in it or select its view explicitly with
  `view:{kind:"worktree",path:"/absolute/path/to/worktree"}`. Do not track or
  restart the daemon to make a worktree visible. On Linux and macOS, a session
  moves along when the agent itself changes its working directory, for example
  into a new worktree.

## Recommended setup for a new worktree

Set `trunk` to the absolute path of the tracked trunk checkout and `dest` to the
absolute path where you want the new worktree. Set `branch` to the new branch
name.

```sh
git -C "$trunk" worktree add -b "$branch" "$dest"
```

After the worktree is created, reconcile its family and inspect the new checkout.

```sh
if command -v gortex >/dev/null; then
  gortex repos reconcile "$trunk" --index "$trunk" &&
    gortex repos explain-view "$dest" --index "$trunk"
fi
```

- The first `reconcile` argument identifies the registered family. Use the
  tracked trunk because the new checkout may still be absent from the catalog.
  The first `explain-view` argument identifies the path to inspect.
- `--index "$trunk"` explicitly relays both commands through a tracked checkout.
  Checkout commands can also relay from an unbound linked worktree through a
  tracked member of the same family.
- The script never runs `track`, `untrack`, `set-primary`, `forget`, or a
  daemon restart.

## Verify

When the automatic checkout is ready,
`gortex repos explain-view <worktree> --index <trunk>` shows these fields.

- `checkout: <admin-name> (<checkout-id>)  automatic/checkout_ready`;
- `answers from:` the trunk corpus (its repo prefix and graph id);
- `route: ... active ... ready=true`;
- `composed: true`.

`gortex repos families --index <trunk>` lists the trunk corpus as the family's
primary. While discovery or publication is pending, check `reason:` in the
explanation and run `explain-view` again once the checkout is ready.

## Recover

- **Wrong primary:** Set `trunk` to the default-branch checkout's absolute path
  and `relay` to the absolute path of a tracked member of the family.
  Run `gortex repos families --family "$relay" --index "$relay"` and match the
  trunk checkout's `graph=` ID to a dedicated graph with `served=true`. If trunk
  is automatic and has no corpus of its own, run
  `gortex track --as-worktree --wait "$trunk"` and check `families` again after
  indexing. Once trunk's dedicated corpus is served, run
  `gortex repos set-primary "$trunk" --index "$relay"` to preview the current
  primary, the epoch, and the affected checkouts. Review the preview and check
  that it reports `ready: true` before rerunning the command with `--confirm`.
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
- **A read reporting the route still rebuilding after a write:** disk changes
  can finish before graph publication. If the write returned a receipt ID,
  query `change` with `operation:"receipt"` and `options.receipt` (or legacy
  `mutation_status` with `receipt`). Retry the graph-dependent read when the
  route is ready.

## Bare repositories

In the common layout `git clone --bare <url> repo/.git` with worktrees
`repo/main`, `repo/<branch>`, running `gortex init`, `gortex track` or
`gortex mcp --index` in `repo/` acts on the worktree that has the
repository's HEAD branch checked out, or on its only worktree. See
[cli.md](cli.md) for the full mapping rules.

## See also

- [cli.md](cli.md) — `gortex track` / `untrack` / `repos` command reference
- [multi-repo.md](multi-repo.md) — workspace slugs and cross-repo graphs
- `gortex guide views` — freshness, exactness and view-selection contract
