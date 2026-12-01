# Upgrading to the next release

## Security hardening that changes behaviour

- **Agents can no longer write Claude Code commands, agents or skills, or
  `.gortex.yaml`.** Agent sessions are refused writes under `.claude/commands/`,
  `.claude/agents/` and `.claude/skills/` at a repository, checkout or package
  root, and to `.gortex.yaml` in any directory. When an agent needs one of
  these changed, it is told to ask you or to use your editor's own file tool,
  which asks you. The operator channel (the CLI) is unchanged.
- **Agent-generated skills are staged, not installed.** For an agent session,
  `generate_skill` now writes to `.gortex/generated-skills/<name>/` (not
  indexed, git-ignored) instead of `.claude/skills/<name>/`, and its result
  says the skill is not active and gives the exact command to move it into
  `.claude/skills/<name>/` once you have reviewed it. An explicit `output_dir`
  under `.claude/skills/` is refused for an agent. From the CLI, skills are
  still written to `.claude/skills/<name>/`. See
  [docs/skills.md](skills.md#bundling-a-directory-as-a-skill-generate_skill).
- **More editor and agent configs are refused for agents:**
  `.vscode/settings.json`, `.cursor/environment.json`, `.devcontainer.json` and
  `.devcontainer/[<name>/]devcontainer.json`, `.zed/tasks.json`,
  `.zed/settings.json`, `.kiro/settings/mcp.json`, `.kiro/hooks/`,
  `.vibe/config.toml` and `.vibe/hooks.toml`, on the same terms as the existing
  list. See [SECURITY.md](../SECURITY.md#file-system-access).
- **sourcekit-lsp does not start beside a build server config.** A Swift
  workspace with a `buildServer.json` or `.bsp/*.json` gets no sourcekit-lsp
  (and its enrichment pass reports skipped) unless
  `GORTEX_ALLOW_LOCAL_BUILD_SERVERS=1` is set in the daemon's environment.
  See [docs/lsp.md](lsp.md).
