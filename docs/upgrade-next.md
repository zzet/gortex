# Upgrading to the next release

## Security hardening that changes behaviour

- **Agents can no longer write Claude Code commands, agents or skills, or
  `.gortex.yaml`.** Agent sessions are refused writes under `.claude/commands/`,
  `.claude/agents/` and `.claude/skills/` at a repository, checkout or package
  root, and to `.gortex.yaml` in any directory. `generate_skill` therefore
  cannot write its default `.claude/skills/<name>/` destination for an agent:
  pass an `output_dir` elsewhere and move the result into place yourself.
  When an agent needs one of these changed, it is told to ask you or to
  use your editor's own file tool, which asks you. The operator channel (the
  CLI) is unchanged.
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
