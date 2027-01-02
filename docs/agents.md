# Agent Integrations

`gortex install` (once per machine) and `gortex init` (once per repo)
auto-configure Gortex for every AI coding assistant detected on your
machine. 21 adapters ship today.

- `gortex install` writes user-level machinery: `~/.claude.json` MCP,
  `~/.claude/skills/gortex-*`, `~/.claude/commands/gortex-*.md`,
  `~/.gemini/antigravity/` Knowledge Items, and user-level hooks.
- `gortex init` writes per-repo machinery: `.mcp.json`, per-agent
  MCP configs (`.cursor/mcp.json`, `.vscode/mcp.json`, …), repo-local
  hooks where supported, marker-guarded community-routing surfaces
  (`AGENTS.md` is canonical for Claude Code), and
  `.claude/skills/generated/` per-community SKILL.md.

Run `gortex doctor` to see what's currently configured — and, past what a
config file can prove, whether the hooks it declares are actually running. Both
commands accept `--agents=<csv>` to constrain setup and
`--agents-skip=<csv>` to exclude an adapter.

## Worktrees and branch views

Agent sessions inherit a view from their CWD. A linked worktree is discovered automatically as an overlay over its Git family's designated primary; agents should not explicitly track it unless the user asks for a dedicated logical graph. Overall queries remain coherent: overlay and primary results are composed, overlay data wins only for duplicate logical identities, and tombstones hide deleted base identities.

Agents must inspect response freshness. `exact: false` means the requested view was not served, and every fallback is read-only. Use `require_exact: true` to reject fallback, `require_fresh: true` to wait for current filesystem state, and an absolute RFC3339 `wait_deadline` to bound the wait. `gortex guide views` prints the full rules: the strict pair is supported only for `change.impact`, `relations.callers|usages|references|dependencies|dependents|implementations` and `trace.call_chain|walk` on a watched dedicated checkout CWD or its `base` graph — other reads keep `require_fresh` and drop `require_exact`, strict reads certify saved bytes only (unpublished overlays refuse), and a degraded watcher rejects strict reads while a healthy one without the fast path uses full checks (`strict_relation_fallback_reason` in daemon status, normal and JSON). Post-edit, send `change.detect` IDs with `require_fresh:true`, `freshness_scope:"relations"` and a future deadline on the first call. When CWD is not the target, pass an explicit selector such as `view:{kind:"worktree",checkout_id:"…"}` or `view:{kind:"git_ref",value:"refs/heads/release",graph_id:"…"}`. Inactive refs provide immutable source and structure with no working-copy LSP or edits. Exact `git_ref` views also support [bounded literal searches](mcp.md#literal-search-on-a-git-ref). Exact worktree edits are supported through the approved coordinator-backed path.

Checkout removal and primary changes are destructive administration. Preview primary closure, family forget, and `set-primary` effects and obtain explicit user confirmation before confirming them.

## Adapter matrix

| Name            | What gets written                                                                               | Mode       | Docs link                                                           |
| --------------- | ----------------------------------------------------------------------------------------------- | ---------- | ------------------------------------------------------------------- |
| `claude-code`   | `.mcp.json`, `.claude/*`, `AGENTS.md` communities block, `CLAUDE.md` import/overview, `.claude/skills/generated/*`, `~/.claude/skills/gortex-*`, `~/.claude/commands/gortex-*.md`, `~/.claude.json` | both       | https://docs.claude.com/en/docs/claude-code/overview                |
| `aider`         | `.aiderignore` block, `CONVENTIONS.md` communities block                                        | project    | https://aider.chat/docs/config/aider_conf.html                      |
| `antigravity`   | `~/.gemini/antigravity/mcp_config.json` + `~/.gemini/config/mcp_config.json`, Knowledge Item, `~/.gemini/config/hooks.json`, `~/.gemini/config/plugins/gortex/rules/AGENTS.md` rule block, `~/.gemini/config/skills/gortex-*`, repo `AGENTS.md` (or `GEMINI.md`) communities block, repo `.agents/skills/gortex-*` | both       | https://antigravity.google/docs/mcp                                 |
| `cline`         | `cline_mcp_settings.json` (per VS Code / Cursor globalStorage), `.clinerules/gortex-communities.md` | both     | https://docs.cline.bot/mcp/mcp-overview                             |
| `codex`         | `~/.codex/config.toml` (`[mcp_servers.gortex]`), lifecycle hooks in `~/.codex/config.toml` or the existing `~/.codex/hooks.json`, `~/.codex/AGENTS.md` rule block, `~/.agents/skills/gortex-*`, `~/.codex/agents/gortex-*.toml`, repo `AGENTS.md` communities block, repo `.agents/skills/gortex-*` | both       | https://learn.chatgpt.com/docs/extend/mcp                           |
| `copilot-cli`   | `~/.copilot/mcp-config.json` (`mcpServers`), `~/.copilot/copilot-instructions.md` rule block, `~/.copilot/skills/gortex-*`, `~/.copilot/agents/gortex-*.agent.md`, `~/.copilot/hooks/gortex.json`, repo `.github/copilot-instructions.md` communities block, repo `.github/skills/gortex-*` | both       | https://docs.github.com/en/copilot/how-tos/copilot-cli/customize-copilot/add-mcp-servers |
| `continue`      | `.continue/mcpServers/gortex.json`, `.continue/rules/gortex-communities.md`                     | project    | https://docs.continue.dev/customize/deep-dives/mcp                  |
| `cursor`        | `.cursor/mcp.json` (project) or `~/.cursor/mcp.json`, `.cursor/rules/gortex-communities.mdc`    | both       | https://docs.cursor.com/en/context/mcp                              |
| `gemini`        | `.gemini/settings.json` or `~/.gemini/settings.json`, `GEMINI.md` communities block             | both       | https://geminicli.com/docs/tools/mcp-server/                        |
| `hermes`        | `~/.hermes/config.yaml` + `profiles/*/config.yaml` (`mcp_servers`), hooks, `~/.hermes/skills/gortex/SKILL.md` | user       | https://hermes-agent.nousresearch.com/docs/user-guide/features/mcp  |
| `kilocode`      | `mcp_settings.json` + `.kilocode/mcp.json`, `.kilocoderules` communities block                  | both       | https://kilo.ai/docs/features/mcp/using-mcp-in-kilo-code            |
| `kimi`          | `.kimi-code/mcp.json` (project) or `~/.kimi-code/mcp.json` + `~/.kimi-code/config.toml` (`UserPromptSubmit` / `PreToolUse` / `Stop` / `SubagentStart` hooks) | both       | https://www.kimi.com/code/docs/en/kimi-code-cli/customization/hooks.html |
| `kiro`          | `.kiro/settings/mcp.json` + steering/hooks or user-level                                        | both       | https://kiro.dev/docs/mcp/configuration                             |
| `muse`          | `.mcp.json` (project) or `~/.config/muse/settings.json`, repo `AGENTS.md` block, repo/global `gortex-*` skills | both       | https://meta-models.github.io/muse-code-sdk/next/guides/extend/mcp-servers/ |
| `oh-my-pi`      | `.omp/mcp.json` + `.omp/gortex.json` sidecar, or `~/.omp/agent/mcp.json` + `~/.omp/agent/gortex.json` sidecar + `~/.omp/agent/skills/<id>/SKILL.md` (paired with external `ohmypi-gortex` plugin); `AGENTS.md` communities block only when `--skills` | both       | https://github.com/gortexhq/ohmypi#readme |
| `opencode`      | `opencode.json` (or existing `opencode.jsonc`) and `~/.config/opencode/opencode.json` MCP stanzas, `AGENTS.md` communities block, repo `.opencode/skills/gortex-*`, `~/.config/opencode/skills/gortex-*`, `~/.config/opencode/commands/gortex-*.md`, `~/.config/opencode/plugin/gortex.js` | both       | https://opencode.ai/docs/mcp                                        |
| `openclaw`      | `~/.openclaw/openclaw.json` (`mcp.servers.gortex`)                                              | user       | https://docs.openclaw.ai/cli/mcp                                    |
| `pi`            | `.pi/settings.json` (`packages`) + `.pi/gortex.json` sidecar, or `~/.pi/agent/settings.json` + `~/.pi/agent/extensions/gortex.json`; `AGENTS.md` communities block only when `--skills` | both | https://github.com/gortexhq/pi#readme |
| `vscode`        | `.vscode/mcp.json` (`servers` key, 1.102+), `.github/copilot-instructions.md` communities block | project    | https://code.visualstudio.com/docs/copilot/chat/mcp-servers         |
| `windsurf`      | `~/.codeium/mcp_config.json`, `.windsurfrules` communities block                                | both       | https://docs.windsurf.com/plugins/cascade/mcp                       |
| `zed`           | `~/.config/zed/settings.json` (`context_servers`), `.rules` communities block                   | both       | https://zed.dev/docs/ai/mcp                                         |

Mode legend: **project** writes inside the repo (`gortex init` only);
**user** writes under `$HOME` (`gortex install` only); **both** means
the adapter splits: `gortex install` writes the user-level pieces and
`gortex init` writes the repo-level pieces.

Note that `copilot-cli` is the standalone `copilot` binary
(`npm i -g @github/copilot`). Copilot inside VS Code is the separate
`vscode` adapter, and the `copilot` LLM provider in `.gortex.yaml` is a
third, unrelated thing — see [`llm.md`](llm.md).

## Skill and hook surfaces per host

Five hosts receive the same 21 skill bodies, each re-wrapped in that
host's own frontmatter from one authoring source. The curated pack is
always user-level, so `gortex init` never adds Gortex markdown to a
repo that teammates have to review; only per-community skills, which
describe that specific codebase, are written into the repo.

| Host | Skills | Slash commands | Sub-agents | Enforcement hooks |
| --- | --- | --- | --- | --- |
| Claude Code | `~/.claude/skills/` | `~/.claude/commands/` | `~/.claude/agents/` | native, `deny` / `enrich` postures |
| Codex CLI | `~/.agents/skills/` | **no** — see below | `~/.codex/agents/*.toml` | native, 4 events |
| OpenCode | `~/.config/opencode/skills/` | `~/.config/opencode/commands/` | not written | **no hook system** — JS plugin bridge |
| GitHub Copilot CLI | `~/.copilot/skills/` | **no** — see below | `~/.copilot/agents/` | native, 4 of 14 events |
| Oh My Pi | `~/.omp/agent/skills/` | **no** (native skills) | bundled in `ohmypi-gortex` | external `ohmypi-gortex` plugin bridge |

The gaps are the hosts', not ours:

- **Codex has no slash-command surface worth targeting.** `$CODEX_HOME/prompts`
  is deprecated in favour of skills and is user-level only, with no
  project directory. Skills are the substitute.
- **Copilot CLI does not read prompt files.** `.github/prompts/*.prompt.md`
  is a VS Code / Visual Studio surface; the CLI maintainers closed the
  request as superseded by skills.
- **OpenCode has no lifecycle-hook configuration at all.** Its only
  extension point is a JS/TS plugin, so Gortex installs one that speaks
  the same bridge protocol the `pi-gortex` package uses. It goes to the
  user-level plugin directory rather than the repo: it is the only
  executable artifact Gortex writes, and the repo-level directory is
  committed.
- **Copilot CLI's `agentStop` carries no context channel** (only a
  decision and a reason), so there is no turn-end briefing on that host.
- **OpenCode sub-agents are not written.** Their `tools` map is keyed by
  tool name and the spelling for an MCP-served tool is unverified; a
  wrong key silently grants nothing.
- **No sub-agent gets a tool allowlist except Claude Code's.**
  Codex has no per-agent allowlist at all, and Copilot's `tools` key expects
  names that Claude's `mcp__gortex__*` spelling does not resolve to. An
  unrecognised entry grants nothing rather than falling back to the full
  toolbox, so both inherit the session's tools instead.

Codex sub-agents are worth one extra note, because the file format has
two ways to fail that leave no error behind. Codex rejects an agent file
outright on a single unknown key, and its `mcp_servers` field is a table
of full server definitions rather than a list of server names — the
intuitive `mcp_servers = ["gortex"]` voids the whole agent. Gortex
therefore emits four keys and no `mcp_servers`; omitting it inherits the
session's servers, which is what we want anyway. Project-scoped
`.codex/agents/` is skipped entirely unless the project is trusted, so
these install user-level only.

Verify a Codex install with `codex doctor`: a rejected agent file shows
up there as a startup warning mentioning `agent role`, while the exit
code stays 0 and everything else loads normally.

`~/.agents/skills` is a shared cross-agent root that both Codex and
OpenCode scan, so one write serves both. Copilot CLI dropped it in
v1.0.66 and needs `~/.copilot/skills`; it also stopped reading
home-level `~/.claude/*` in v1.0.36.

Hook postures differ by host and are worth knowing before debugging a
quiet integration: Codex gates every hook behind per-hook trust
(`/hooks` inside Codex), Copilot CLI fails **closed** on a `preToolUse`
non-zero exit but fails **open** on a timeout, and the OpenCode bridge
fails open on any error so a broken plugin can never break a session.

Tool-usage guidance is agent-neutral. Every named MCP connection receives the
same mandatory, compact workflow in the server initialization response.
Adapters also install that workflow where their host exposes a persistent
rules, skill, or extension surface; the wording names only the 21 public tools
and the exact `gortex call` fallback. Codebase-derived community routing still
lives in per-repo instruction files because it is workspace-specific.

### Verifying batch writes

Claude Code, OpenCode and Antigravity can omit MCP result metadata. With
matching local Gortex hooks and server support, a one-use receipt lets the
hook verify the original batch without relying on the text the model sees.
A failed batch, preview or replay cannot claim a file just because it was
already dirty. The hook does not stage changes or retry the write.

## Compact MCP surface

Every MCP client connection receives the same 21-tool compact surface
in `hide` mode by default, whether or not its `initialize` carried a
`clientInfo.name`. The complete static roster is documented in
[`mcp.md`](mcp.md#compact-mcp-surface). Only internal session-less
callers (the HTTP dashboard and `/v1` REST routes) retain the server
default. Explicit forwarded, operator, or instruction-profile policy
wins over the client default. Wire-format negotiation is independent, so an
unknown named client remains on JSON unless it is separately
GCX-capable.

An MCP-capable host MUST call the compact tools directly. In
particular, use `read({target:{file:"..."}})` for a
known source file; it MUST NOT spawn a shell command merely to relay
the same request. A harness that exposes Bash but no native Gortex MCP
functions MUST use the exact CLI mirror instead:

```bash
gortex call read \
  --arg target='{"file":"internal/mcp/server.go"}'

gortex call search \
  --arg operation=symbols \
  --arg query=Server.addTool
```

The CLI accepts the same compact tool names and argument objects; it
does not translate them to legacy names. See the
[`gortex call` reference](cli.md#compact-surface-mirror-for-bash-only-harnesses)
for mutation previews, schema discovery, repository selection, and
the distinction between tool `dry_run` and CLI `--dry`.

## Subagent tool propagation

A *subagent* runs in a fresh context window with its own scoped tool
allowlist. Whether a subagent can use Gortex's MCP tools depends
entirely on whether that allowlist names them — a subagent does **not**
automatically inherit every tool the parent has.

- **Claude Code** has a first-class subagent concept with per-subagent
  tool allowlists, and Gortex propagates explicitly. `gortex install`
  writes two subagent definitions to `~/.claude/agents/` —
  `gortex-search` (locate / trace / explore) and `gortex-impact`
  (blast-radius / verification) — each with an explicit
  `tools: mcp__gortex__…` frontmatter listing exactly the graph tools it
  needs. The plugin ships the same two subagents with
  `tools: mcp__plugin_gortex_gortex__…` names for its plugin-scoped MCP server.
  The allowlist is **graph-only by construction**: it contains no
  `Bash`/`Grep`/`Glob`, so a spawned subagent cannot escape the graph.
  A `PreToolUse` Task hook additionally briefs spawned subagents. The
  allowlists are validated in CI (`subagents_test.go`) so a tool rename
  can't silently drop a subagent's access. Programmatic access:
  `claudecode.SubAgentTools(def)` parses an allowlist out of a definition.
- **Session-inheriting hosts** (e.g. `opencode`): subagents inherit the
  *parent's* MCP session at the client level, so they see Gortex tools
  transparently **only if the host propagates the session to the child**.
  This is a client-side behaviour — Gortex configures the MCP server for
  the host but cannot force a client to share its session with a subagent.
- **Hosts with no subagent concept**: the question does not arise; the
  single agent already holds the configured Gortex tools.

If a subagent reports it cannot see `mcp__gortex__*` tools, check the
subagent's own tool allowlist first — that is where propagation is
decided, not the server.

## Common CLI flags

```
# Machine-wide (run once)
gortex install                       # user-level MCP, skills, slash commands, hooks
gortex install --start --track       # also spawn daemon + track current dir
gortex install --agents=claude-code  # constrain to one adapter
gortex install --dry-run --json      # plan-only, JSON report

# Per repo (run in each project)
gortex init                          # interactive: only asks about hooks
gortex init --yes                    # skip prompt, use defaults
gortex init --analyze                # include a richer CLAUDE.md codebase overview
gortex init --no-skills              # skip community-routing generation
gortex init --skills-min-size 5 --skills-max 10
gortex init --agents=claude-code,cursor     # allow-list
gortex init --agents-skip=antigravity       # block-list
gortex init --dry-run --json         # plan, emit JSON report
gortex init --force                  # overwrite merge-preserved keys
gortex init --hooks-only             # refresh supported agent hooks only

# Observe-only
gortex doctor                        # config + hook activity + adoption
gortex doctor --json                 # machine-readable report (always complete);
                                     # environment.proxy_last_event and
                                     # proxy_last_abnormal_event come from the
                                     # `gortex mcp` event log
gortex doctor --redact               # safe to paste into an issue
gortex doctor --all                  # include adapters that are not installed
```

## Adapter contract

Every adapter under `internal/agents/<name>/` implements the
`agents.Adapter` interface:

- `Name()` — stable identifier used by `--agents`
- `DocsURL()` — upstream docs link (for `--json` reports)
- `Detect(env)` — cheap filesystem/`PATH` probe; never writes
- `Plan(env)` — returns the set of files Apply *would* touch,
  without writing
- `Apply(env, opts)` — performs the writes, respecting
  `opts.DryRun` and `opts.Force`

Every write funnels through one of the shared helpers, never through
`os.WriteFile` directly:

| Helper | Use it for |
| --- | --- |
| `agents.WriteIfNotExists` | a file the user owns after we create it (never overwritten) |
| `agents.WriteOwnedFile` | a file Gortex regenerates (skips when byte-identical) |
| `agents.MergeJSON` / `MergeTOML` / `MergeYAML` | a config file shared with the host and the user |
| `agents.UpsertMarkedBlock` | a marker-guarded block inside a human-edited markdown file |
| `agents.UpsertMCPServer` / `RemoveMCPServer` | the `gortex` MCP stanza in any config shape |
| `agents.UpsertMCPServerApprovalList` | a per-tool approval list, preserving a user-narrowed one |

Those helpers provide:

- Atomic temp-file-plus-rename — a partial failure can't leave a
  half-written config
- Uniform dry-run handling — no adapter has its own bool
- Structured `FileAction` results — `--json` and doctor speak the
  same vocabulary
- Malformed-file backup — a user with broken JSON gets a `.bak`
  sibling instead of silent data loss

## Per-agent notes

### claude-code

The primary integration, split across the two commands.

**`gortex install` (user-level, once per machine)** writes:

- `~/.claude.json` — MCP stanza pointing at `gortex mcp`
- `~/.claude/settings.json` — user-level Claude Code hooks
  (unless `--no-hooks`)
- `~/.claude/skills/gortex-*/SKILL.md` — curated tool-usage skills
  (`gortex-guide`, `gortex-explore`, `gortex-debug`, `gortex-impact`,
  `gortex-refactor`), one source of truth per user instead of copied
  into every repo
- `~/.claude/commands/gortex-*.md` — slash commands
  (`/gortex-guide`, etc.), also codebase-agnostic and therefore
  user-level

**`gortex init` (per repo)** writes:

- `.mcp.json` — project MCP stanza
- `.claude/settings.json` — MCP permissions merge
  (`mcp__gortex__*` allowlist)
- `.claude/settings.local.json` — repo-local hooks (unless
  `--no-hooks`)
- `AGENTS.md` — canonical marker-guarded community-routing block
  (`<!-- gortex:communities:start -->` /
  `<!-- gortex:communities:end -->`) when `--skills` is enabled
- `CLAUDE.md` — imports `@AGENTS.md` exactly once when community routing
  is generated; its marker-guarded block carries only the Claude-specific
  codebase overview from `--analyze`
- `.claude/skills/generated/<DirName>/SKILL.md` — one per detected
  community, regenerated each run so the content tracks the graph

**Stop hook in two scopes.** `gortex init` always writes its hooks, Stop
included, to `.claude/settings.local.json`. Claude Code merges user and
project settings and runs every declaration, so a Gortex Stop hook already in
`~/.claude/settings.json` or the project's `.claude/settings.json` means Stop
runs twice. `gortex init` and `gortex install` warn about this, naming both
files; they neither skip Stop nor delete any entry. To run Stop once, remove
the Gortex Stop entry from one of the two files (re-running either command
writes it back into its own file). `gortex doctor` reads the user and project
settings of the agent and reports a Gortex Stop declared in both scopes. The
other events are written identically by both commands by design and are not
flagged. A Stop whose command is not a `gortex hook`, or whose binary no
longer exists, does not count as declared.

Hooks installed today: **PreToolUse**, **PostToolUse**, **Stop**,
**SessionStart**, **UserPromptSubmit**, **SubagentStart**,
**SubagentStop**.

SessionStart carries the orientation block. It is registered with no
matcher, so it fires for every source — `startup`, `resume`, `clear`,
`fork`, and `compact` — and the `compact` source additionally receives
the post-compaction snapshot. That placement is deliberate: Claude Code
rebuilds a compacted window from the summary, the most recent exchanges,
and up to five recently-read files that it re-reads and re-injects as
`system-reminder` blocks, and SessionStart is the only compaction-adjacent
event that can inject context to say so. PreCompact cannot — its output
contract is `decision: "block"` only — so gortex no longer installs a
PreCompact hook, and re-running `gortex init` / `gortex install` removes
the one older releases wrote (PreCompact hooks of your own are kept). The
`gortex hook` handler still accepts the event from an install that has not
been refreshed; it records telemetry and deliberately emits nothing.

PostToolUse also runs after a native `Edit`, `Write` or `MultiEdit`, in every
hook mode. When the edit changed how many arguments a Go function or method
takes, it names the calls in the same repository that no longer match, for
example `Greet now takes 2 arguments; 2 calls don't match: main.go:5 (passes 1),
main.go:8 (passes 1)`. It re-reads the calling files, so calls already updated
are not listed. A method call is named only when the calling file shows the
receiver's type or a language server resolved it. A call in a file that is never
built together with the edited one, such as a Windows file after an edit to a
Unix one, is left out. The hook says nothing about a call it cannot judge from
syntax, such as `Greet(f())`, or when the answer takes longer than 300 ms, so
silence does not mean every call still compiles.
An installation from before this check needs `gortex install` again: the
matcher that starts the hook after an edit lives in the installed settings.

Stop carries the post-turn diagnostics briefing (test targets, guards, dead
code, coverage and contract findings for the session's uncommitted edits).
It is informational: it asks for no reply, and a session gets it only when
its change set or the findings changed since the last report it was given.
Repo-wide contract findings are shown once until they change. Two Stop
entries for one session (user and project settings) emit one report. To turn
the briefing off, set `GORTEX_HOOK_STOP_DIAGNOSTICS=off` (in the `env` block
of the agent's settings file, or the shell the agent runs in). The Stop hook
keeps resetting per-turn state and every other hook keeps working. With the
briefing off, `gortex doctor` reports a silent Stop hook as expected. For
Claude Code, a string in the `env` block of the user-level `settings.json`,
including an empty string, takes precedence over the shell `gortex doctor`
runs in. Otherwise doctor uses the value from that shell.

> **Daemon outage = per-call enforcement stands down.** Every per-call
> surface (PreToolUse denies and graph advisories, PostToolUse follow-ups,
> and the Codex / Kimi / Pi / Hermes mirrors) checks daemon reachability
> first and stays quiet while the daemon socket cannot be dialed — guidance
> that mandates Gortex MCP tools is untrue the moment the daemon cannot
> serve them. The SessionStart briefing announces rule-only enforcement to a
> session that starts mid-outage; a session the outage begins in gets one
> PreToolUse notice (once per session) carrying the same stance. The
> localization terminal deny is daemon-independent and deliberately stays
> live. Enforcement resumes automatically on the next tool call once the
> daemon is back.

#### When Claude Code's `deny` posture blocks a call

`--mode=deny` returns `permissionDecision: "deny"` for a native `Read`,
`Grep` or `Glob` only when all of these hold (the localization terminal deny is
separate and ignores the posture):

- **The target is source code the daemon confirms is indexed.** The hook asks
  the daemon on each call.
- **Its repository is ready.** While it is loading or could not be loaded,
  native reads and searches are allowed.
- **An agent is connected to Gortex for this workspace.** If the daemon reports
  no agent MCP session for the workspace, and the hook has not seen a Gortex
  tool call from this session, the hook allows the call and says so once per
  session. Another session in the same workspace counts, so `deny` can still
  block a session that has no Gortex tools itself.

Native `Edit`, `Write` and `MultiEdit` are denied on the same conditions, with
the matching `edit` operation in the reason. These stay allowed:

- **Files the graph does not hold yet,** such as a new file, and files outside
  the tracked repositories.
- **Files in a linked git worktree,** wherever the session runs. `Edit` and
  `Write` get advice there, as in the other postures.
- **Checkouts that Gortex refuses to write to.**

`GORTEX_HOOK_BLOCK_EDIT=0` keeps native edits advisory in `deny`. Setting it to
`1` also blocks shell writes, and `Edit` and `Write` in linked worktrees, and
applies to every posture that denies. `MultiEdit` is governed only by `deny`. The other hosts that run these postures and report their edit
tools to the hook follow the same rules. In Codex, the opt-in `deny` posture
covers `apply_patch`.

If the daemon is reachable but does not answer in time, or it tracks the file
but has not indexed it yet, `Read` gets advice in `additionalContext` with no
`permissionDecision`. This is the same text in `deny`, `enrich`,
`consult-unlock` and `nudge`, because the postures only change what happens to
a call that would be denied. A busy daemon can therefore make the postures look
identical.

To compare postures by hand, wait until `gortex daemon status` reports
`ready`. Then use a new `session_id` for each posture, and first send it a
`PreToolUse` event for a Gortex MCP tool with `--mode=deny`. Without that event,
`deny` stands down when no agent is connected; sending it with
`--mode=consult-unlock` would unlock native reads.

### aider

Aider has no native MCP client today. We install an `.aiderignore`
block telling Aider to skip Gortex's cache dirs so it doesn't waste
tokens ingesting them.

### antigravity

MCP is registered in both `~/.gemini/antigravity/mcp_config.json`
(IDE) and `~/.gemini/config/mcp_config.json` (agy CLI / Antigravity
2.0), and a Knowledge Item at
`~/.gemini/antigravity/knowledge/gortex-workflow/` feeds the IDE's
knowledge panel.

`gortex install` also writes the user-level pieces: a `gortex` entry in
`~/.gemini/config/hooks.json` (SessionStart, PreInvocation, PreToolUse,
PostToolUse and Stop, each running `gortex hook --agent=antigravity
--event=<event>`; `--hook-mode` is honoured), the rule block in
`~/.gemini/config/plugins/gortex/rules/AGENTS.md`, and the curated
skills under `~/.gemini/config/skills/`. PreToolUse matches every tool;
PostToolUse matches MCP calls only, to check Gortex localization results
and verify committed batch edits. An `"enabled": false` on the `gortex` hook
entry is kept across re-installs.

Antigravity's MCP config has no working-directory field, so `gortex
mcp` inherits the directory of the process that starts it. When that is
`$HOME` or `/` (as seen with the IDE), graph tools answer
`repo_not_tracked` rather than guess a repo. If you work in one repo,
start Antigravity with `ANTIGRAVITY_WORKSPACE=/path/to/repo` in its
environment; the MCP server inherits it.

`gortex init` merges the communities block into `AGENTS.md` (or into an
existing `GEMINI.md` when the repo has no `AGENTS.md`) and writes the
generated skills to `.agents/skills/`. `gortex uninstall --global`
removes the hook entry, rule block, plugin manifest, unedited skills and
the shipped KI, keeping anything you changed.

### cline

Extension ID `saoudrizwan.claude-dev`. We write
`cline_mcp_settings.json` to each VS Code and Cursor globalStorage
directory that exists. Auto-approval field is `alwaysAllow` (not
`autoApprove`, which is a different field in the schema).

### codex

OpenAI Codex CLI stores config in `~/.codex/config.toml`. We
upsert a `[mcp_servers.gortex]` table there. `gortex install` also merges the
active instruction profile into `~/.codex/AGENTS.md` between
`<!-- gortex:rules:start -->` / `<!-- gortex:rules:end -->` markers — Codex
loads that file into every session, so it is the Codex analogue of
`~/.claude/CLAUDE.md`. The body is inlined rather than `@`-included because
Codex reads AGENTS.md as literal markdown; `gortex instructions switch`
refreshes the copy in place. Skip it with `--no-claude-md`. If
`~/.codex/AGENTS.override.md` exists, Codex reads that instead and the
installer says so.

Updating `config.toml` preserves unrelated top-level sections, including
project trust, with their original comments and quoting. Gortex also keeps
neighboring tables inside edited sections when the TOML can address them
separately. Formatting can change inside a rewritten table, inline table or
hook event.

> **Trust the hooks or they do nothing.** Codex records trust against each
> non-managed hook's current hash and **skips new or changed hooks until you
> review them**. A fresh `gortex install` therefore leaves the Gortex hooks
> configured but inert, and nothing in `config.toml` distinguishes the two
> states. Run `/hooks` inside Codex, review the gortex entries, and trust
> them — and again after any upgrade that changes a hook definition (the
> installer prints a reminder whenever it writes or changes one). Until then
> `SessionStart` never fires, which is the surface that puts the Gortex rule
> in front of the model.

To tell the two states apart, run `gortex doctor`. It correlates the Codex
config, the hook-invocation log, the Codex session transcripts, and the savings
ledger into one verdict — *hooks configured but none has run* is the
untrusted-hook signature, reported as a blocker with the `/hooks` remedy.
A single event that never ran while its siblings did is a different
diagnosis: the siblings prove the hooks run, so it is never a blocker.
Codex's `Stop` fires only when a session ends cleanly — long-lived sessions
that are killed or still open never reach it — so its silence is reported as
INFO. Any other silent event is a WARN pointing at that event's entry, with a
hint to re-trust that one entry via `/hooks`, since Codex records trust per
hook and an upgrade that changes one definition lapses only its trust.
`--redact` hashes repo paths and branch names so the report can be pasted into
an issue, `--json` emits it machine-readably, and the exit status is non-zero
when a blocker is found.

Codex reads hook declarations from `~/.codex/hooks.json` and inline `[hooks]`
tables in `~/.codex/config.toml`. Gortex reuses `hooks.json` when it is the only
file that declares hooks. Without JSON declarations, it uses the inline TOML
tables. MCP settings and `[hooks.state]` approvals stay in `config.toml`.

When both files declare hooks, `gortex install` and `gortex init --hooks-only`
ask you to consolidate the layer before changing its hooks. Codex ties trust
to the source file and the hook's position within its event. Review moved hooks
in `/hooks` after consolidating. `gortex doctor` shows where hooks are declared
and warns about Gortex events declared in both files. It also reports when
`[features] hooks = false` disables all hook execution.

`gortex doctor` also checks the `[mcp_servers.gortex]` entry itself, as
`mcp_stanza` in the agent's `install` object of `--json`: `current` (installing
from this binary would change nothing), `stale` (an upgrade changed what the
installer writes), `stale_command_missing` (the command it runs no longer
exists, so Codex cannot start the server; a blocker), `missing`, or `foreign`
(an entry Gortex did not write, which is left alone). For `stale` and
`stale_command_missing` the remedy is `gortex install --agents=codex`.

When hooks are enabled
(the default), Codex receives user-level hooks. The default posture remains
advisory. A team can opt into `deny`, `rewrite`, or `suppress` by setting
`GORTEX_CODEX_HOOK_MODE` while running `gortex init --hooks-only`; the selected
posture is written into the managed hook commands.

Current Codex hook coverage:

| Surface | Coverage |
| ------- | -------- |
| `SessionStart` | Matches `startup|resume|clear|compact` and emits graph-tools orientation for new, resumed, cleared, and compacted sessions. |
| Hook-observable local-tool `PreToolUse` terminal gate | Uses one match-all installer-owned hook so an enforceable localization `answer_ready` contract blocks every local tool Codex routes through `PreToolUse`, including Bash, `apply_patch`, MCP tools, and other local function tools. Hosted tools such as `WebSearch`, and specialized paths that opt out of the default hook path, are outside this host boundary. Without a terminal marker it is a local no-op; advisory completion still permits non-navigation contract operations. |
| Bash `PreToolUse` | Advises by default; `deny` hard-blocks graph-detectable fallback reads/searches; `rewrite` converts only an unambiguous indexed `cat <source>` into the exact public `gortex call read` mirror. Compound or ambiguous commands remain advisory. A shell command that would *rewrite* indexed source — `sed -i` / `perl -pi`, a `>` / `>>` redirect, `tee`, or an inline interpreter script opening the path for writing (or reading it and writing it back) — gets the same advice Edit and Write get, escalating to a hard block under `GORTEX_HOOK_BLOCK_EDIT`. Writing a path the daemon does not know is a new file and passes through. Inline Python (`python3 -c`, a `python3 - <<EOF` heredoc, also behind `uv run` / `env` / `timeout` and, for inline scripts and nested shells only, `exec` / `nohup` / `setsid` / `nice` / `command` / `nvm exec` / `direnv exec` — not `chroot` or other roots/hosts) is parsed with the tree-sitter Python grammar: a script that opens an indexed source file — by literal path, or through a variable holding one — gets the verdict Read gets, and a script that reads a file and writes it back is an edit and gets the shell-write answer above; `os.open` with literal read-only `os.O_*` flags is a read, and with write flags gets the shell-write answer unless the rest of the command is denied. A command run as text — the `-c` string of `bash` / `sh` / `dash` / `zsh`, or a literal command line passed to `os.system`, `os.popen` or `subprocess` — gets the whole Bash answer, one level deep, where its working directory is known. A script that walks a literal directory and reads the files it finds gets the deny Grep with that `path:` gets when the daemon reports source under it. Only the loops agents write for this are matched, whole: `for root, dirs, files in os.walk(…)` with one `for f in files`, `for f in os.listdir(…)`, or `for p in glob.glob(…)` / `Path(…).rglob(…)`, with optional `'.git' in root` prunes and an optional `endswith` filter (or one `and` a test on the file's contents), where the file's name and path are only built into the path, read, printed or filtered. As with Grep's `glob`, a walk filtered to docs or data passes; so does any other loop shape, a script that writes a path it builds (a codemod is an edit), and one that only lists names. A standalone syntax check (`ast.parse(open(p).read())` whose result is discarded), data files, paths outside the tracked repos, scripts that do not parse, and other interpreters pass through; so does a relative path after a `cd`, a `chdir`, or a launcher option (`env -C`, `uv run --directory`) the hook cannot follow. |
| Gortex MCP `read` `PreToolUse` | Advises broad file/editing-context reads by default; `deny` blocks them; `rewrite` preserves the request and adds `options.compress_bodies=true`. Selector-driven reads with no explicit operation are covered. |
| Bash `PostToolUse` | Adds graph context for grep/search, source reads, and conservative file-list shapes: `find -name`, `fd`, `ls`, `tree -fi`, and `git ls-files`; bounded `sed`/`awk` reads get file graph context. Execution-capable or ambiguous forms are no-ops. |
| Gortex `edit.batch` and `batch_edit` | The default advisory install does not request evidence automatically. Explicit `commit_evidence` requests keep their chosen version. In `rewrite` mode, Gortex can add `v2` for a trusted local server advertising support. When evidence is requested, Gortex checks the file on disk and reconstructs the original in memory before crediting the session. Otherwise it records the intended paths, not verified changes. Previews and status lookups record neither. |
| `apply_patch` `PreToolUse` | `deny` blocks a patch that updates or overwrites indexed source and points to `edit`. New files, deletions and linked worktrees pass. The other postures leave patches alone. |
| `apply_patch` and single-file Gortex edits | Records the targets at `PreToolUse` so they remain in scope alongside verified batches. These path records do not verify individual changes. |
| `apply_patch` `PostToolUse` | Runs `detect_changes`, extracts affected symbol IDs, then reports tests, guards, and contracts. The completed mutation is never rolled back by the hook. If the host omits `session_id`, the report covers the whole working tree and says so. |
| `UserPromptSubmit` | Re-surfaces prompt-relevant indexed symbols on every turn so long sessions do not rely on the initial reminder alone. |
| `gortex init --hooks-only` | Refreshes Codex hooks without rewriting the MCP server config, `AGENTS.md`, or other adapter surfaces. |

**Batch rewrite permissions:** Codex requires an explicit `allow` with rewritten input. Gortex only adds evidence in `acceptEdits`, `auto` or `bypassPermissions` mode. This gives the hook's approval, not just a hint. Codex can still require separate MCP tool approval. To leave approval entirely to Codex, keep the advisory default and request `commit_evidence` explicitly.

Postures:

```bash
# Existing behavior (default).
GORTEX_CODEX_HOOK_MODE=enrich gortex init --hooks-only

# Enforce graph-detectable fallback reads/searches.
GORTEX_CODEX_HOOK_MODE=deny gortex init --hooks-only

# Rewrite only requests whose semantics can be preserved.
GORTEX_CODEX_HOOK_MODE=rewrite gortex init --hooks-only

# Replace enrichable raw PostToolUse results with graph feedback.
GORTEX_CODEX_HOOK_MODE=suppress gortex init --hooks-only
```

Current [Codex hook behavior](https://developers.openai.com/codex/hooks)
implements deny and `updatedInput`. It does not implement the nominal
`suppressOutput` field; the `suppress` posture therefore uses the supported
PostToolUse result-replacement decision and never emits
`suppressOutput`.

Intentional Codex lifecycle gaps are tracked separately from missing tool
coverage:

| Surface | Intentional status |
| ------- | ------------------ |
| `PreCompact` / `PostCompact` | Not installed. `SessionStart(source="compact")` restores the mandatory workflow after compaction without paying for two more lifecycle hooks. |
| `Stop` | Installed. The post-turn working-tree diagnostics ride a top-level `systemMessage`, because Codex's Stop output schema has no `hookSpecificOutput`; the hook continues a turn (`decision: block`) only when a localization claim check fails. |
| Native output-suppression fields | Not emitted while Codex rejects `suppressOutput` and `updatedMCPToolOutput`; the opt-in `suppress` posture uses supported PostToolUse result replacement. |

`apply_patch` mutation handling and opt-in deny/rewrite/suppress postures are
implemented and are no longer intentional gaps.

### continue

Continue.dev still accepts JSON block files under
`.continue/mcpServers/` even though its native format is YAML with
metadata headers. We write the JSON form today for zero-dependency
simplicity; upgrading to the YAML+metadata form is tracked.

### cursor

Project-level `.cursor/mcp.json` (written by `gortex init`);
`~/.cursor/mcp.json` (written by `gortex install`). Env key is `env`
(not `environment`). Cursor does not expose a user-level rules
surface, so community-routing lives per-repo at
`.cursor/rules/gortex-communities.mdc` — regenerated each `gortex
init` run so it tracks the current graph.

### gemini

Gemini CLI reads `.gemini/settings.json` (project) and
`~/.gemini/settings.json` (user). Distinct from the antigravity
adapter despite the shared `~/.gemini/` prefix.

### kilocode

Kilo Code is a Cline fork with its own globalStorage key
(`kilocode.kilo`). We write to every candidate globalStorage path
(VS Code + Cursor + Insiders variants) plus `.kilocode/mcp.json`
when a project-level directory exists.

### kimi

Kimi Code CLI keeps MCP servers in `.kimi-code/mcp.json` (project, via
`gortex init`) or `~/.kimi-code/mcp.json` (user, via `gortex install`),
and user-level lifecycle hooks in `~/.kimi-code/config.toml` as a
`[[hooks]]` array. Kimi appends a hook's plain stdout to the model
context on exit 0, so Gortex sends soft guidance as plain text and uses
the documented `hookSpecificOutput.permissionDecision = "deny"` shape
only to block an indexed whole-file read.

Current Kimi hook coverage (all gated to Gortex-enabled projects so the
machine-wide user hook stays inert elsewhere):

| Surface | Coverage |
| ------- | -------- |
| `UserPromptSubmit` | Injects graph symbols relevant to the prompt before the model runs. |
| `PreToolUse` | Redirects native `Read`/`Grep`/`Glob`/`Bash` to graph tools — a hard `deny` for an indexed whole-file read, soft plain-stdout guidance otherwise — plus compact `read` shaping for broad file/editing-context operations. Shell rewrites of indexed source (`sed -i`, `>` redirects, `tee`) are redirected to `edit` / `refactor` as advice; `Edit` and `Write` of it are blocked in `deny`. |
| `Stop` | Runs post-turn diagnostics (changed symbols → test targets, guards, dead code, coverage, contracts) and prints them as informational context, only when they changed since the last report. `GORTEX_HOOK_STOP_DIAGNOSTICS=off` turns the briefing off. |
| `SubagentStart` | Briefs a spawned subagent with `smart_context` results and the tool-swap table so it doesn't default to raw `Read`/`Grep`. |

The diagnostics and briefing hooks reach the daemon over its unix
socket (the hook port's HTTP surface is served only under
`--http-addr`), and every path degrades to a silent no-op when the
payload is malformed, the cwd is outside a Gortex project, or the
daemon is unreachable — so normal Kimi flow is never blocked by the
integration.

### kiro

Workspace `.kiro/settings/mcp.json` + steering/hooks via `gortex
init`; `~/.kiro/settings/mcp.json` via `gortex install` (steering
and hooks are project-scoped in Kiro's runtime so they stay per-repo).
The MCP entry carries `autoApprove` and explicit `disabled: false`
keys Kiro's UI expects.

### muse

Muse Code (Meta's terminal coding agent) keeps MCP servers under the
`mcpServers` key: `.mcp.json` at the repo root (project, via
`gortex init` — the same file the Claude Code adapter owns, so the
two converge on one `gortex` entry) or `settings.json` inside
`$XDG_CONFIG_HOME/muse` (default `~/.config/muse`, user, via
`gortex install`, which is created with the required
`schema_version`). A project entry carries no `type` key — an entry
with `command` is already treated as stdio — and project scope never
adds or rewrites one, so it converges with the copilot-cli adapter
instead of fighting over it (verified live: typeless and `stdio`
load, `local` does not). The user settings entry carries the explicit
`"type": "stdio"` the host's own `mcp add` writes, under whichever
root key the file already uses (`mcpServers`, or legacy
`mcp_servers` — never both). A Gortex-authored stanza with a stale
launch is healed in place, and a user-owned `gortex` entry is never
touched. `gortex init` also merges the communities routing block into
the repo's `AGENTS.md` (what `muse init` scaffolds) and writes
generated per-community skills to `.agents/skills/gortex-*`;
`gortex install` writes the codebase-agnostic curated pack to
`~/.config/muse/skills/gortex-*`. One known limit: in a repository the
copilot-cli adapter has also configured, the shared entry ends up with
`"type": "local"`, which this host does not load — and the project file
layers over `settings.json`, so the user-level entry is overridden
there too. `gortex init` still reports success (there is nothing to
converge: rewriting the value would restart the back-and-forth), and
logs a line saying why the server will be missing. Choosing one value
both clients accept is a separate cross-adapter call. Lifecycle hooks and a user-level
rule block are not installed yet — Muse's hook surface is managed
outside the config file here — so the first version is MCP +
routing + skills.

### oh-my-pi

Oh My Pi (`omp`, a Bun/TypeScript Pi fork) reads native MCP configuration
from `.omp/mcp.json` (project) and `~/.omp/agent/mcp.json` (global) using
standard `mcpServers`. Agent directory resolution matches OMP 19+:
a named non-default `$OMP_PROFILE` / `$PI_PROFILE` resolves to
`~/<configDir>/profiles/<profile>/agent` (taking precedence over
`$PI_CODING_AGENT_DIR`); in the default profile `$PI_CODING_AGENT_DIR`
overrides the full agent directory, falling back to `~/<configDir>/agent`
where `<configDir>` defaults to `.omp` (`$PI_CONFIG_DIR`).

`gortex init` writes `.omp/mcp.json`, writes `.omp/gortex.json` only when
non-default hook flags are set (never `bin`), and merges the communities
routing block into `AGENTS.md` when `--skills` is enabled. `gortex install`
writes `~/.omp/agent/mcp.json` (`0600`), the non-default sidecar
`~/.omp/agent/gortex.json`, and Gortex's curated skill pack under
`~/.omp/agent/skills/<id>/SKILL.md` (synced via `skillpack` on
`gortex install`, `gortex instructions switch`, and `gortex upgrade`).
Lifecycle hooks and read-only graph subagents live in the external
`ohmypi-gortex` plugin, which requires Gortex 0.64.13 or later. Gortex
0.64.12 supports OMP’s native MCP connection only.

```bash
omp plugin install github:gortexhq/ohmypi
```

In OMP's `bash` tool, run `mcp-gortex <command> --help` for arguments,
for example `mcp-gortex explore --help`. To send the full argument object:

```bash
mcp-gortex explore -j '{"operation":"task","task":"Trace the configuration loader"}'
```

In JavaScript `eval`, the equivalent is
`await gortex.explore({operation:"task",task:"Trace the configuration loader"})`
(see `help://eval/gortex`). If your version lists individual MCP tools instead,
use those names directly. MCP tool identifiers are not shell commands.

### opencode

The MCP config is written to a root `opencode.json` (or merged into an
existing `opencode.json` / `opencode.jsonc`) — the files OpenCode
actually reads. It does **not** read `.opencode/config.json`, which
Gortex wrote historically. Project files always use `mcp.gortex` so
teammates on OpenCode 1 and 2 can share them.

In the user config, `gortex install` uses `mcp.gortex` on OpenCode 1.
On OpenCode 2 it registers `mcp.servers.gortex` with `codemode: false`
for direct calls, retaining custom commands, environment variables and
disabled status when migrating an existing server. An `enabled` override
without a server `type` stays in place. Global uninstall recognizes both
layouts.

**OpenCode 2:** use the same executable for the server and hook. Keep just
one registration; the hook cannot verify which server ran an ambiguous call.
OpenCode 2 loads plugins from both `plugin/` and `plugins/`, so the
installed `~/.config/opencode/plugin/gortex.js` works as it is. For a plugin
file you add yourself, OpenCode prefers `plugins/`; you can also put it in a
local plugin directory as `index.js` and list the directory in `plugins`. See [MCP servers](https://opencode.ai/docs/mcp-servers/) and
[plugin loading](https://opencode.ai/docs/plugins/).

### openclaw

Config lives at `~/.openclaw/openclaw.json`. OpenClaw advertises
JSON5 but accepts strict JSON, which is what we emit. Servers go
under `mcp.servers.<name>`. A file with JSON5 beyond comments and
trailing commas, such as unquoted keys, is left as it is; setup then
names the entry to add by hand.

### pi

**Pi has no MCP support, by design**, so instead of an `mcpServers`
stanza the bridge is a Pi package:
[`pi-gortex`](https://github.com/gortexhq/pi). It is a thin MCP client of
its own, spawning one persistent `gortex mcp` child per session,
registering the daemon's tool surface as native Pi tools, and re-creating
the same read-discipline enforcement the other agents get. It is
versioned and released independently of the gortex binary, and `pi
update` moves it.

**Project-local settings require a one-time trust confirmation** the first
time Pi opens the repo, and Pi installs the package itself on the next
startup after that. Nothing the installer can do beyond writing the entry.

### vscode

**Schema changed in 2026.** VS Code's native MCP runtime (1.102+)
uses `{"servers": {...}}`, not the Copilot-Chat legacy
`{"mcpServers": {...}}`. `type` is inferred from `command`
presence, so stdio servers don't need a type field.

### windsurf

**Path changed in 2026.** Current canonical path is
`~/.codeium/mcp_config.json`. The legacy
`~/.codeium/windsurf/mcp_config.json` is left in place. `--force`
removes only the `gortex` entry from it and keeps your other servers.
If nothing else is left, the file is moved to a `.bak-<time>` backup.

### zed

Zed calls its MCP registry `context_servers`, not `mcpServers`.
Settings file is platform-specific:

- macOS: `~/.config/zed/settings.json`
- Linux: `$XDG_CONFIG_HOME/zed/settings.json` (defaulting to `~/.config/zed/settings.json`)
- Windows: `%APPDATA%\Zed\settings.json`

On macOS, an older Gortex release wrote to
`~/Library/Application Support/Zed/settings.json`. Setup removes the
`gortex` entry from that legacy file and deletes the file when nothing
else is left in it.

Each entry takes `source: "custom"` alongside the usual
`command/args/env`.

## Troubleshooting

- **Config file malformed**: If an adapter finds invalid JSON/TOML
  it writes a `.bak` sibling before replacing the file with the
  merged result. Check alongside the original.
- **Comments are gone**: Setup writes plain JSON. If it merged into a
  settings file with comments (Zed, VS Code, OpenClaw, Gemini CLI,
  `.jsonc`), the original is next to it as `.bak-<time>`.
- **Hook command points at `/tmp/…`**: `gortex init` heals stale
  ephemeral paths automatically on re-run.
- **"Already configured" but tools missing**: re-run with
  `--force` to overwrite our entries; or delete the `gortex`
  stanza from the config and re-run without `--force`.
- **CI / scripted install**: pass `--yes --json` and parse the
  report.
