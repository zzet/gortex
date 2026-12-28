package mcp

import (
	"bytes"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/spf13/viper"

	"github.com/zzet/gortex/internal/pathkey"
)

// gitConfigReadLimit bounds how much of one git config file is parsed. A clone
// with thousands of branches has a config of several hundred kilobytes.
const gitConfigReadLimit = 16 << 20

// gitConfigMaxFiles bounds how many config files one include chain may visit.
const gitConfigMaxFiles = 32

// gitConfigReferencedPaths returns the paths a repository's git config makes
// part of its Git metadata although they live outside the Git directory:
// core.hooksPath (git runs hooks from it; a relative value is taken from the
// worktree root) and every include.path / includeIf.<cond>.path file (git
// reads it as config; a relative value is taken from the directory of the
// config file that names it). Includes are followed recursively, and every
// includeIf is honoured whatever its condition. configs are the repository's
// config files — the common config and the worktree's config.worktree.
func gitConfigReferencedPaths(worktree string, configs ...string) []string {
	var out []string
	seen := map[string]bool{}
	queue := append([]string(nil), configs...)
	for len(queue) > 0 && len(seen) < gitConfigMaxFiles {
		file := filepath.Clean(queue[0])
		queue = queue[1:]
		if seen[file] {
			continue
		}
		seen[file] = true
		hooks, includes := gitConfigRefs(file)
		for _, h := range hooks {
			out = append(out, resolveGitConfigPath(worktree, h))
		}
		for _, inc := range includes {
			p := resolveGitConfigPath(filepath.Dir(file), inc)
			out = append(out, p)
			queue = append(queue, p)
		}
	}
	return out
}

// resolveGitConfigPath expands ~/ and anchors a relative path at base, then
// resolves links leniently so the result compares against resolved targets.
func resolveGitConfigPath(base, p string) string {
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, p[2:])
		}
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(base, p)
	}
	return resolveLinksLenient(resolveNearestExistingAncestor(filepath.Clean(p)))
}

type gitConfigCacheEntry struct {
	mod      time.Time
	size     int64
	hooks    []string
	includes []string
}

var gitConfigCache sync.Map // path -> gitConfigCacheEntry

// gitConfigRefs returns the core.hooksPath values and include paths one
// config file declares, cached by modification time and size.
func gitConfigRefs(file string) (hooks, includes []string) {
	info, err := os.Stat(file)
	if err != nil || !info.Mode().IsRegular() {
		return nil, nil
	}
	if v, ok := gitConfigCache.Load(file); ok {
		e := v.(gitConfigCacheEntry)
		if e.mod.Equal(info.ModTime()) && e.size == info.Size() {
			return e.hooks, e.includes
		}
	}
	f, err := openRegularFile(file)
	if err != nil {
		return nil, nil
	}
	data, err := io.ReadAll(io.LimitReader(f, gitConfigReadLimit))
	_ = f.Close()
	if err != nil {
		return nil, nil
	}
	for _, e := range parseGitConfig(string(data)) {
		switch {
		case e.section == "core" && e.key == "hookspath" && e.value != "":
			hooks = append(hooks, e.value)
		case (e.section == "include" || e.section == "includeif") && e.key == "path" && e.value != "":
			includes = append(includes, e.value)
		}
	}
	gitConfigCache.Store(file, gitConfigCacheEntry{mod: info.ModTime(), size: info.Size(), hooks: hooks, includes: includes})
	return hooks, includes
}

type gitConfigEntry struct {
	section string // lower-cased section name, without subsection
	key     string // lower-cased variable name
	value   string
}

// parseGitConfig is a small git-config reader: [section], [section "sub"]
// and [section.sub] headers, `key = value` and bare `key` lines, quoted
// values with \" \\ \n \t escapes, # and ; comments outside quotes, and
// backslash line continuation. It only has to find the variables
// gitConfigRefs needs, so malformed lines are skipped rather than reported.
func parseGitConfig(text string) []gitConfigEntry {
	var out []gitConfigEntry
	section := ""
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if line[0] == '[' {
			end := strings.IndexByte(line, ']')
			if end < 0 {
				continue
			}
			header := strings.TrimSpace(line[1:end])
			name := header
			if j := strings.IndexAny(header, " \t\"."); j >= 0 {
				name = header[:j]
			}
			section = strings.ToLower(name)
			line = strings.TrimSpace(line[end+1:])
			if line == "" || line[0] == '#' || line[0] == ';' {
				continue
			}
		}
		key, rest, hasValue := strings.Cut(line, "=")
		key = strings.ToLower(strings.TrimSpace(key))
		if key == "" || strings.ContainsAny(key, " \t") {
			continue
		}
		if !hasValue {
			out = append(out, gitConfigEntry{section: section, key: key})
			continue
		}
		// Gather continuation lines: an unquoted trailing backslash joins
		// the next line.
		value := []byte(rest)
		for bytes.HasSuffix(value, []byte(`\`)) && !bytes.HasSuffix(value, []byte(`\\`)) && i+1 < len(lines) {
			i++
			value = append(value[:len(value)-1], lines[i]...)
		}
		out = append(out, gitConfigEntry{section: section, key: key, value: parseGitConfigValue(string(value))})
	}
	return out
}

func parseGitConfigValue(raw string) string {
	var b strings.Builder
	quoted := false
	var pendingSpace []byte
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		switch {
		case c == '"':
			quoted = !quoted
			continue
		case c == '\\' && i+1 < len(raw):
			i++
			b.Write(pendingSpace)
			pendingSpace = pendingSpace[:0]
			switch raw[i] {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			default:
				b.WriteByte(raw[i])
			}
			continue
		case !quoted && (c == '#' || c == ';'):
			return strings.TrimSpace(b.String())
		case !quoted && (c == ' ' || c == '\t'):
			if b.Len() > 0 {
				pendingSpace = append(pendingSpace, c)
			}
			continue
		}
		b.Write(pendingSpace)
		pendingSpace = pendingSpace[:0]
		b.WriteByte(c)
	}
	return b.String()
}

// agentConfigFiles are the agent and editor configuration files that run
// commands, register tools or instruct agents, as trailing path components,
// refused at a project root. A pattern ending in "**" covers everything
// beneath that directory; a component with glob characters ("*",
// "*.code-workspace") is matched with path.Match.
//
// The list covers the tools Gortex integrates with (internal/agents): a new
// adapter's project config belongs here, which
// TestAgentWritesRefuseEveryAdapterProjectConfig checks. Configuration of
// tools Gortex does not integrate with is ordinary project content; the
// entries for such tools are kept but are not a guarantee (SECURITY.md).
var agentConfigFiles = [][]string{
	{".claude", "settings.json"},
	{".claude", "settings.local.json"},
	{".claude", "hooks", "**"},
	{".mcp.json"},
	{".cursor", "mcp.json"},
	{".cursor", "hooks.json"},
	{".cursor", "environment.json"}, // install / start / terminal commands
	{".cursor", "cli.json"},         // Cursor CLI permissions, incl. shell commands
	{".vscode", "tasks.json"},
	{".vscode", "mcp.json"},
	{".vscode", "settings.json"}, // MCP servers, tool and interpreter paths
	{".vscode", "launch.json"},   // debug configurations run programs and pre-launch tasks
	{"*.code-workspace"},         // settings, tasks, launch and MCP in one file
	{".devcontainer.json"},       // initializeCommand runs on the host
	{".devcontainer", "devcontainer.json"},
	{".devcontainer", "*", "devcontainer.json"},
	{".zed", "tasks.json"},
	{".zed", "settings.json"}, // context servers, language server binaries
	{".kiro", "settings", "mcp.json"},
	{".kiro", "hooks", "**"},
	{".vibe", "config.toml"}, // MCP servers, tool permissions
	{".vibe", "hooks.toml"},
	{"opencode.json"}, // MCP servers, commands, permissions
	{"opencode.jsonc"},
	{".opencode", "**"}, // agents, commands, plugins (code opencode runs)
	{".roo", "mcp.json"},
	{".amazonq", "mcp.json"},
	{".windsurf", "hooks.json"},
	{".aider.conf.yml"}, // lint / test commands aider runs
	{".github", "hooks", "*.json"},
	{".idea", "runConfigurations", "**"},
	{".codex", "config.toml"},
	{".codex", "hooks.json"},
	{".gemini", "settings.json"},
	{".clinerules", "hooks", "**"}, // scripts Cline runs
	{".continue", "mcpServers", "**"},
	{".continue", "agents", "**"}, // whole configs, which may add MCP servers
	{".continue", "assistants", "**"},
	{".continue", "configs", "**"},
	{".continue", "settings.json"}, // hooks
	{".continue", "settings.local.json"},
	{".continuerc.json"}, // merged into the config, MCP servers included
	{".kilocode", "**"},  // MCP servers, config and plugins (code Kilo runs)
	{".kilo", "**"},      // the same, under the newer name
	{"kilo.json"},        // MCP servers, commands, permissions
	{"kilo.jsonc"},
	{".kimi-code", "mcp.json"},
	{".kimi-code", "local.toml"}, // permission rules
	{".omp", "**"},               // MCP servers, hooks, tools, extensions, the Gortex sidecar
	{"mcp.json"},                 // Oh My Pi's portable MCP fallback
	{".pi", "**"},                // packages, extensions, the Gortex sidecar
	{".gortex", "providers.json"},
}

// anyDepthAgentConfig are agent configuration paths refused at any depth
// outside a fixture, example or template tree, not only at a project root:
// Claude Code discovers nested .claude/commands, agents and skills, and
// sourcekit-lsp nested build server configs.
var anyDepthAgentConfig = [][]string{
	{".claude", "commands", "**"}, // slash commands, which may pre-approve tools
	{".claude", "agents", "**"},   // subagent definitions: prompts and tool grants
	{".claude", "skills", "**"},   // model-invoked skills, which may pre-approve tools
	{".agents", "skills", "**"},   // the same skills, as other agents load them
	{".github", "skills", "**"},
	{".gemini", "commands", "**"}, // custom commands, which may run shell commands
}

// languageServerBuildConfig are paths that decide what code a language server
// Gortex starts will run, refused at every depth with no fixture exemption:
// Gortex opens files in fixture, example and template trees too, and these
// servers look for the files in every directory above the one they open.
// Committed copies of the build files themselves (Package.swift, Gemfile,
// *.csproj, ...) stay writable; the servers are kept away from uncommitted
// ones where documents are opened (internal/semantic/lsp build gates).
var languageServerBuildConfig = [][]string{
	// sourcekit-lsp: a build server config names a command the server runs;
	// its own config can lift SwiftPM's sandbox; .swiftpm and .build hold
	// SwiftPM's configuration (mirrors, registries) and the dependency
	// checkouts whose manifests it evaluates.
	{"buildServer.json"},
	{".bsp", "**"},
	{".sourcekit-lsp", "**"},
	{".swiftpm", "**"},
	{".build", "**"},
	// rust-analyzer: a workspace rust-analyzer.toml overrides the client's
	// build settings (build scripts, override commands); cargo config names
	// the rustc, wrapper and environment cargo runs, in every directory above
	// the crate; a toolchain file can point rustup at another toolchain
	// directory whose binaries run.
	{"rust-analyzer.toml"},
	{".cargo", "config"},
	{".cargo", "config.toml"},
	{"rust-toolchain"},
	{"rust-toolchain.toml"},
	// rust-analyzer: a rust-project.json describes a non-Cargo workspace,
	// including the commands that produce its build data.
	{"rust-project.json"},
	// phpactor: its workspace config can include the project's Composer
	// autoloader, which Gortex turns off.
	{".phpactor.json"},
	{".phpactor.yml"},
	// Python: a server that runs an interpreter (pyright, to read sys.path)
	// processes the .pth files of that interpreter's site-packages, and
	// pyrefly also looks for a virtual environment in the project.
	{"*.pth"},
	{"pyvenv.cfg"}, // a venv's home = picks the interpreter and stdlib it runs
	{".venv", "**"},
	{"venv", "**"},
	{"site-packages", "**"},
	// Installed dependency trees a language server loads as code: the
	// workspace TypeScript server and its plugins, ruby-lsp's composed
	// bundle, and the Terraform provider binaries terraform-ls starts.
	{"node_modules", "**"},
	// typescript-language-server also resolves tsserver from Yarn PnP's
	// SDK directories and VS Code's PnPify copy before falling back to the
	// server installation. .pnp.cjs and its loader are Yarn's runtime hooks.
	{".yarn", "sdks", "**"},
	{".pnpm", "sdks", "**"},
	{".vscode", "pnpify", "**"},
	{".pnp.cjs"},
	{".pnp.loader.mjs"},
	{".ruby-lsp", "**"},
	{".terraform", "**"},
}

// isGortexConfigName reports a leaf Gortex reads as its own config, refused
// at any depth: .gortex.yaml (a tracked repository's root copy, and the
// nearest one above a client's working directory, which picks the workspace
// and with it the remote daemon a query is routed to), plus every other name
// the ".gortex" config lookup has accepted (a bare .gortex or .gortex.<ext>
// for any extension viper parses).
func isGortexConfigName(leaf string) bool {
	lower := strings.ToLower(leaf)
	if lower == ".gortex" {
		return true
	}
	ext, ok := strings.CutPrefix(lower, ".gortex.")
	return ok && slices.Contains(viper.SupportedExts, ext)
}

// agentConfigTarget reports whether path — as spelled or symlink-resolved —
// is agent or editor configuration that runs commands or adds tools: a file in
// agentConfigFiles (or under one of its directory patterns) sitting at a
// project root, anything under an anyDepthAgentConfig directory outside a
// fixture tree, a languageServerBuildConfig path anywhere, or a Gortex config
// name anywhere. A project root is a
// repository or worktree root (it holds a .git entry), the session's checkout
// (anchors), or a workspace / package root (it holds a manifest such as go.mod
// or package.json) that is not inside a test-fixture, example or template
// tree. Names compare case-insensitively, and on Windows a trailing dot or
// space and an NTFS stream suffix are ignored, as the filesystem does. Copies
// of agent and editor configuration in fixtures (testdata/.vscode/tasks.json)
// stay writable: no tool loads them from there. Language server build
// configuration does not get that exemption, since Gortex itself opens fixture
// files in the servers that read it.
func agentConfigTarget(path writeGuardPath, anchors ...string) (string, bool) {
	var candidateBuf [3]string
	for _, c := range path.appendSpellings(candidateBuf[:0]) {
		vol := filepath.VolumeName(c)
		raw := strings.FieldsFunc(c[len(vol):], func(r rune) bool { return r == '/' || r == filepath.Separator })
		parts := make([]string, len(raw))
		for i, part := range raw {
			parts[i] = normalizeConfigComponent(part)
		}
		if len(parts) > 0 && isGortexConfigName(parts[len(parts)-1]) {
			return c, true
		}
		dirOf := func(start int) string {
			if !filepath.IsAbs(c) {
				return filepath.Join(raw[:start]...)
			}
			return vol + string(filepath.Separator) + filepath.Join(raw[:start]...)
		}
		for _, pattern := range languageServerBuildConfig {
			if _, ok := matchAgentConfig(parts, pattern); ok {
				return c, true
			}
		}
		for _, pattern := range anyDepthAgentConfig {
			if start, ok := matchAgentConfig(parts, pattern); ok && !inFixtureTree(dirOf(start), anchors) {
				return c, true
			}
		}
		for _, pattern := range agentConfigFiles {
			if start, ok := matchAgentConfig(parts, pattern); ok && isAgentConfigRoot(dirOf(start), anchors) {
				return c, true
			}
		}
	}
	return "", false
}

// normalizeConfigComponent folds the spellings Windows resolves to the same
// directory entry — a trailing dot or space, an NTFS stream suffix such as
// "::$DATA" — onto the plain name. Elsewhere those are distinct names.
func normalizeConfigComponent(name string) string {
	if runtime.GOOS != "windows" {
		return name
	}
	if i := strings.IndexByte(name, ':'); i >= 0 {
		name = name[:i]
	}
	return strings.TrimRight(name, ". ")
}

// matchAgentConfig returns where pattern starts in parts: as the trailing
// components for a file, or anywhere with something beneath it for a
// directory pattern ending in "**".
func matchAgentConfig(parts, pattern []string) (int, bool) {
	if pattern[len(pattern)-1] == "**" {
		dir := pattern[:len(pattern)-1]
		for i := 0; i+len(dir) < len(parts); i++ {
			if componentsEqualFold(parts[i:i+len(dir)], dir) {
				return i, true
			}
		}
		return 0, false
	}
	if len(parts) < len(pattern) {
		return 0, false
	}
	start := len(parts) - len(pattern)
	return start, componentsEqualFold(parts[start:], pattern)
}

// inFixtureTree reports whether dir lies in a fixture, example or template
// tree below its enclosing repository or checkout.
func inFixtureTree(dir string, anchors []string) bool {
	for d := dir; ; d = filepath.Dir(d) {
		if isRepoOrAnchor(d, anchors) {
			return false
		}
		if fixtureDirs[strings.ToLower(filepath.Base(d))] {
			return true
		}
		if parent := filepath.Dir(d); parent == d {
			return false
		}
	}
}

// projectManifests mark a workspace or package root.
var projectManifests = []string{
	"go.mod", "go.work", "package.json", "pyproject.toml", "setup.py", "Cargo.toml", "pom.xml",
	"build.gradle", "build.gradle.kts", "settings.gradle", "settings.gradle.kts", "Gemfile",
	"composer.json", "mix.exs", "deno.json", "Package.swift", "pubspec.yaml", "project.json",
}

// fixtureDirs are trees whose files are data, not configuration a tool loads.
var fixtureDirs = map[string]bool{
	"testdata": true, "fixtures": true, "__fixtures__": true, "examples": true, "templates": true,
}

func isAgentConfigRoot(dir string, anchors []string) bool {
	if isRepoOrAnchor(dir, anchors) {
		return true
	}
	manifest := false
	for _, name := range projectManifests {
		if isRegularFile(filepath.Join(dir, name)) {
			manifest = true
			break
		}
	}
	if !manifest {
		return false
	}
	// A manifest inside a fixture tree (below the enclosing repository or
	// checkout) is test data.
	for d := dir; ; d = filepath.Dir(d) {
		if isRepoOrAnchor(d, anchors) {
			return true
		}
		if fixtureDirs[strings.ToLower(filepath.Base(d))] {
			return false
		}
		if parent := filepath.Dir(d); parent == d {
			return true
		}
	}
}

func isRepoOrAnchor(dir string, anchors []string) bool {
	for _, a := range anchors {
		if a != "" && pathkey.EqualPaths(resolveNearestExistingAncestor(a), resolveNearestExistingAncestor(dir)) {
			return true
		}
	}
	_, err := os.Lstat(filepath.Join(dir, ".git"))
	return err == nil
}

// componentsEqualFold compares path components a against pattern b, case and
// full Unicode case-fold equivalently; a component of b with glob characters
// is matched with path.Match ("*" matches any one component).
func componentsEqualFold(a, b []string) bool {
	for i := range a {
		if strings.ContainsAny(b[i], "*?[") {
			if ok, _ := path.Match(pathkey.FoldCase(b[i]), pathkey.FoldCase(a[i])); !ok {
				return false
			}
			continue
		}
		if pathkey.FoldCase(a[i]) != pathkey.FoldCase(b[i]) {
			return false
		}
	}
	return true
}
