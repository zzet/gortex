# Pull-request actions

The daemon exposes a small set of data-only MCP tools over your repository's
pull requests:

- **`list_prs`** — list a repo's PRs with a one-shot review-state
  classification (DRAFT / BASE_MISMATCH / CHANGES_REQUESTED / APPROVED /
  STALE / READY), a normalized CI rollup, and per-PR merge blockers.
- **`get_pr_impact`** — map a PR's changed files to the symbols they define,
  score PR-level risk across five axes, and group the affected surface by
  community and by caller/test file. Set `receipt: true` for a small,
  privacy-safe review receipt.
- **`triage_prs`** — rank a repo's open PRs by graph-derived review priority
  (highest risk first, deterministic).
- **`conflicts_prs`** — find PRs touching the same graph communities and
  suggest a merge order.

These tools are **read-only** — none of them edits code or posts to GitHub.

## Providing a GitHub token to the daemon

The process fetching PR data uses the first available credential:

1. `GH_TOKEN`
2. `GITHUB_TOKEN`
3. **Only with `GORTEX_USE_GH_AUTH=1`**, the GitHub CLI (`gh`) login for the
   target host. Leave the setting unset to keep environment-token-only access.

The daemon uses **its own environment**, not the calling shell's. To reuse a
login without copying a token, run the following in PowerShell (current
session only). Skip the login step if you're already signed in:

```powershell
gh auth login
$env:GORTEX_USE_GH_AUTH = '1'
gortex daemon start --detach   # or: gortex daemon restart
```

Start or restart the daemon under the same OS account, with a trusted `gh`
on its `PATH` and access to that account's credential store. For a managed
service, set the variable in the service environment and restart the service.
Changing a shell variable does not update a running daemon. Neither a repo's
`.gortex.yaml` nor an MCP argument can opt in.

For GitHub Enterprise, sign in with `gh auth login --hostname HOST` for the
host selected by `GITHUB_API_URL` or `GH_HOST`. The same precedence applies.

**Access:** clients allowed to call the daemon's forge tools can use the
account's GitHub permissions. PR reads don't post anything. Explicit live
`publish_review` (legacy `post_review` or `gortex review --post`) calls use the
same credential and can write comments. Restrict access to trusted clients or
prefer a scoped read-only token if you only need PR data.

In CI, a per-PR Action's `GITHUB_TOKEN` is picked up automatically — no extra
configuration is needed.

## When no token is available

If no token is resolvable **and** you did not supply already-fetched data,
each tool degrades gracefully instead of failing:

```json
{ "error": "forge unavailable",
  "hint": "set GH_TOKEN (or GITHUB_TOKEN) in the daemon environment, or run gh auth login and restart the daemon with GORTEX_USE_GH_AUTH=1" }
```

A GitHub rate-limit is surfaced as a typed degradation carrying the
Retry-After hint:

```json
{ "error": "rate limited", "retry_after_s": 42 }
```

## Skipping the network with caller-supplied data

Every tool accepts an optional caller-supplied data path so an agent (or a CLI
front-end) that already fetched the PR data can avoid a refetch:

- `list_prs` accepts `prs` — a JSON array of already-fetched PR objects.
- `get_pr_impact` accepts `files` — a JSON array of changed file paths.
- For `triage_prs` and `conflicts_prs`, supply both `prs` and `files` (a JSON
  object mapping each PR number to its changed file paths). Missing data
  may still require a fetch.
- For `suggest_reviewers`, use symbol `ids` or a local git `base` instead of
  a PR `number`.

With all required inputs supplied, these paths need neither a GitHub request
nor a `gh` credential lookup. Triage also reuses recently fetched PR files.

## Per-PR reviewer graph bundle

`gortex prs bundle <number>` writes a self-contained, reviewer-focused slice of
the knowledge graph to a JSON file (`--out`, default `pr-<number>-bundle.json`):

- the PR's **changed files**,
- the graph-joined **impact** — the blast radius, the five-axis PR-risk score,
  and a small privacy-safe **review receipt** (risk tier + next-safe-action +
  merge-blocker verdict) — taken verbatim from `get_pr_impact`,
- the ranked **reviewer suggestions** from `suggest_reviewers` (CODEOWNERS +
  recent authorship + co-change experts).

The bundle is deterministic for an unchanged PR (the changed-file list is
sorted and the JSON is stably indented), so it can be uploaded as a CI artifact
and diffed across runs. The command is daemon-first: the forge supplies the
changed-file set and the daemon joins it against the indexed graph — no second
in-process index. A failing `suggest_reviewers` (missing token / CODEOWNERS)
does not sink the bundle; the reviewers section is simply omitted.

### Wiring it into CI

A ready-to-use GitHub Action template lives at
[`.github/workflows/gortex-pr-review.yml.example`](../../.github/workflows/gortex-pr-review.yml.example).
The `.yml.example` suffix means GitHub does **not** run it as-is — copy it to
`.github/workflows/gortex-pr-review.yml` in your repository to enable it. On
each `pull_request` it builds gortex, starts the daemon, indexes the checked-out
repo, runs `gortex prs bundle <N>`, and uploads the bundle with
`actions/upload-artifact`. It maps the Action-provided `GITHUB_TOKEN` to
`GH_TOKEN` so the daemon self-serves the PR's changed files with no extra secret
configuration.
