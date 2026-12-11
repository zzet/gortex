package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/excludes"
	"github.com/zzet/gortex/internal/pathkey"
)

// ConfigManager merges GlobalConfig + per-repo WorkspaceConfig.
// It loads the GlobalConfig once at construction and caches workspace
// configs (per-repo .gortex.yaml) on demand with a sync.RWMutex.
type ConfigManager struct {
	global    *GlobalConfig
	workspace map[string]*Config // repoPrefix → workspace config
	// workspacePaths tracks the absolute filesystem root for each
	// repoPrefix. Needed by EffectiveExclude to locate the repo's own
	// `.gitignore` file. Populated by LoadWorkspaceConfig regardless of
	// whether `.gortex.yaml` exists, so a repo without workspace config
	// still gets gitignore-respecting behaviour.
	mappedWorktrees sync.Map // resolved working tree -> configured bare root
	workspacePaths  map[string]string
	mu              sync.RWMutex
	// revision is a monotonically increasing epoch for immutable views built
	// from global and per-repo config. Readers can cache those views and pay
	// only an atomic load until configuration state actually changes.
	revision atomic.Uint64
	logger   *zap.Logger
	// excludeCache memoizes the per-repo `.gitignore` parse and the layered
	// exclude list so EffectiveExclude — called on every indexer walk and
	// per-file reconcile — does not re-read and re-merge on every call.
	excludeCache   *excludeCache
	lookupMu       sync.Mutex
	lookupGlobal   *GlobalConfig
	lookupRevision uint64
	pathSnapshot   *RepoPathSnapshot
	trackGlobal    *GlobalConfig
	trackRevision  uint64
	trackSnapshot  *RepoTrackSnapshot
}

// NewConfigManager creates a ConfigManager by loading the GlobalConfig
// from the given path. If globalPath is empty, the default path is used.
// A missing GlobalConfig file is not an error (returns empty config).
func NewConfigManager(globalPath string) (*ConfigManager, error) {
	var gc *GlobalConfig
	var err error
	if globalPath != "" {
		gc, err = LoadGlobal(globalPath)
	} else {
		gc, err = LoadGlobal()
	}
	if err != nil {
		return nil, fmt.Errorf("loading global config: %w", err)
	}

	return &ConfigManager{
		global:         gc,
		workspace:      make(map[string]*Config),
		workspacePaths: make(map[string]string),
		logger:         zap.NewNop(),
		excludeCache:   newExcludeCache(),
	}, nil
}

// RepoPathLookup reuses one root lookup until global repository settings change.
// Workspace publications do not rebuild it: daemon warmup publishes once per repo.
func (cm *ConfigManager) RepoPathLookup() RepoPathLookup {
	return cm.repoPathLookup(cm.Global())
}

func (cm *ConfigManager) repoPathLookup(gc *GlobalConfig) RepoPathLookup {
	return cm.repoPathSnapshot(gc).Lookup
}

// RepoPathSnapshot reuses canonical roots until the repository settings change.
func (cm *ConfigManager) RepoPathSnapshot() *RepoPathSnapshot {
	return cm.repoPathSnapshot(cm.Global())
}

func (cm *ConfigManager) repoPathSnapshot(gc *GlobalConfig) *RepoPathSnapshot {
	cm.lookupMu.Lock()
	defer cm.lookupMu.Unlock()
	var (
		revision uint64
		entries  []RepoEntry
	)
	if gc != nil {
		v := gc.repoView()
		revision = v.revision
		if cm.lookupGlobal == gc && cm.lookupRevision == revision && cm.pathSnapshot != nil {
			return cm.pathSnapshot
		}
		entries = v.allEntries()
	}
	cm.pathSnapshot = gc.repoPathSnapshot(entries, pathkey.CanonicalPath)
	cm.lookupGlobal, cm.lookupRevision = gc, revision
	return cm.pathSnapshot
}

// SetLogger sets the logger for the ConfigManager.
func (cm *ConfigManager) SetLogger(logger *zap.Logger) {
	if logger != nil {
		cm.logger = logger
	}
}

// Global returns the underlying GlobalConfig.
func (cm *ConfigManager) Global() *GlobalConfig {
	cm.mu.RLock()
	global := cm.global
	cm.mu.RUnlock()
	return global
}

// Revision returns the current configuration epoch. It changes after every
// successful global reload and whenever LoadWorkspaceConfig changes cached
// per-repo state.
func (cm *ConfigManager) Revision() uint64 {
	if cm == nil {
		return 0
	}
	return cm.revision.Load()
}

// Reload re-reads the GlobalConfig from disk, keeping the same config
// path, AND re-reads every per-repo `.gortex.yaml` this manager has seen.
// Used by the daemon's `reload` control RPC to pick up manual edits to
// either file without a full process restart.
//
// The per-repo re-read is not optional bookkeeping. This used to drop the
// workspace caches and wait for a "lazy" re-read, but the only writer of
// those caches is LoadWorkspaceConfig, which runs at track / index time
// and never on this path — so the lazy re-read never happened. Worse,
// workspacePaths is what EffectiveExclude uses to locate a repo's own
// `.gitignore`, so dropping it left every tracked repo running with no
// workspace config AND no gitignore layer (builtin-only admission) until
// the process restarted: strictly worse than the stale state the drop was
// meant to avoid.
//
// Every file is read before anything is published, so a concurrent
// indexer walk never observes a config-less window.
func (cm *ConfigManager) Reload() error {
	cm.mu.Lock()
	path := cm.global.ConfigPath()
	known := make(map[string]string, len(cm.workspacePaths))
	for prefix, repoPath := range cm.workspacePaths {
		known[prefix] = repoPath
	}
	cm.mu.Unlock()

	var fresh *GlobalConfig
	var err error
	if path != "" {
		fresh, err = LoadGlobal(path)
	} else {
		fresh, err = LoadGlobal()
	}
	if err != nil {
		return fmt.Errorf("reload global config: %w", err)
	}

	reread := make(map[string]*Config, len(known))
	var dropped []string
	for prefix, repoPath := range known {
		cfg, authoritative := cm.readWorkspaceConfig(prefix, repoPath)
		switch {
		case !authoritative:
			// Present but unreadable / malformed — keep the last good
			// parse rather than silently downgrading the repo to global
			// defaults on a transient I/O error or a half-saved edit.
		case cfg == nil:
			// The `.gortex.yaml` is gone; so are its overrides.
			dropped = append(dropped, prefix)
		default:
			reread[prefix] = cfg
		}
	}

	// Apply per prefix rather than swapping the whole map: a repo tracked
	// concurrently with this reload must not be erased by a map snapshot
	// taken before it existed.
	cm.mu.Lock()
	cm.global = fresh
	for prefix, cfg := range reread {
		cm.workspace[prefix] = cfg
	}
	for _, prefix := range dropped {
		delete(cm.workspace, prefix)
	}
	cm.revision.Add(1)
	cm.mu.Unlock()
	return nil
}

// LoadWorkspaceConfig loads a .gortex.yaml from the given repo root
// and caches it under the given repoPrefix. If the file is missing, any
// entry cached under that prefix is dropped (global defaults will
// apply). If the file exists but is unreadable or malformed, a warning
// is logged and the last good parse is kept.
func (cm *ConfigManager) LoadWorkspaceConfig(repoPrefix, repoPath string) {
	cfg, authoritative := cm.readWorkspaceConfig(repoPrefix, repoPath)
	cm.publishWorkspaceConfig(repoPrefix, repoPath, cfg, authoritative)
}

// PrepareWorkspaceConfig reads a repository's config and excludes without
// publishing a prefix binding. The returned commit accepts the final prefix
// and publishes the prepared snapshot without file I/O. Callers recheck
// ownership before calling it.
func (cm *ConfigManager) PrepareWorkspaceConfig(repoPrefix, repoPath string, lookup RepoPathLookup) (*Config, func(string)) {
	workspace, authoritative := cm.readWorkspaceConfig(repoPrefix, repoPath)
	if !authoritative {
		workspace = cm.LastGoodWorkspace(repoPrefix, repoPath)
	}
	cm.excludeCache.forgetChain(repoPath)
	cfg := cm.repoConfig(repoPrefix, workspace, repoPath, lookup)
	return cfg, func(prefix string) {
		// Publish the same snapshot used to build cfg, even after a rekey.
		cm.publishPreparedWorkspaceConfig(prefix, repoPath, workspace, authoritative)
	}
}

// readWorkspaceConfig reads and parses a repo's `.gortex.yaml`. The second
// return reports whether the result reflects what is on disk: it is false
// only when the file exists but could not be read or parsed, in which case
// the caller keeps whatever it had cached. A (nil, true) result means the
// file genuinely does not exist.
func (cm *ConfigManager) readWorkspaceConfig(repoPrefix, repoPath string) (*Config, bool) {
	configPath := filepath.Join(repoPath, ".gortex.yaml")

	// The parse uses the same byte parser as ParseWorkspaceFileInto
	// (yaml.Unmarshal over the caller's seed): what
	// the daemon ignores here is exactly what `gortex init` warns about
	// and what `config exclude list` annotates. The seed is repoConfigSeed
	// so the daemon's index-workers env override survives.
	cfg := repoConfigSeed()
	data, err := os.ReadFile(configPath)
	if err == nil {
		err = parseWorkspaceInto(data, cfg)
	}
	switch {
	case err == nil:
	case os.IsNotExist(err):
		// No workspace config — global defaults will apply.
		return nil, true
	default:
		// Malformed or unreadable workspace config — log warning, keep
		// the last good parse rather than silently downgrading the repo
		// to global defaults on a transient I/O error or a half-saved
		// edit.
		msg := "malformed workspace config, keeping the last good parse"
		var pe *workspaceParseError
		if !errors.As(err, &pe) {
			msg = "failed to read workspace config"
		}
		cm.logger.Warn(msg,
			zap.String("repo", repoPrefix),
			zap.String("path", configPath),
			zap.Error(err))
		return nil, false
	}

	// yaml.Unmarshal silently drops keys at any depth that it does not
	// know — most often a mistyped key such as `index.ignore` (the real
	// ones are top-level exclude / legacy index.exclude). Surface them so
	// a one-word typo does not silently change what gets indexed.
	unknown, semanticBatch := workspaceConfigKeys(data)
	if len(unknown) > 0 {
		cm.logger.Warn("workspace config contains keys gortex does not recognize — they are ignored",
			zap.String("repo", repoPrefix),
			zap.String("path", configPath),
			zap.Strings("keys", unknown))
	}
	if len(semanticBatch) > 0 && slugWarned.First(configPath+"\x00semantic_batch") {
		cm.logger.Warn("workspace semantic batch settings do not configure the daemon",
			zap.String("path", configPath),
			zap.Strings("keys", semanticBatch),
			zap.String("hint", "configure the daemon's .gortex.yaml or start it with --config"))
	}

	sanitizeRepoSlugs(cfg, configPath, cm.logger)
	if len(cfg.CrossWorkspaceDeps) > 0 {
		if slugWarned.First(configPath + "\x00cross_workspace_deps") {
			cm.logger.Warn("ignoring cross_workspace_deps in a repository's own config; declare them on the repo's entry in the global config (cross_workspace_deps under repos) instead",
				zap.String("path", configPath))
		}
		cfg.CrossWorkspaceDeps = nil
	}
	return cfg, true
}

// publishWorkspaceConfig publishes a per-repo state transition and advances
// revision only when the cached state actually changes. authoritative says
// whether cfg reflects what is on disk: a failed read/parse updates only the
// remembered path and leaves the cached config alone, while an authoritative
// nil (no `.gortex.yaml` on disk) drops it — deleting the file must stop its
// overrides applying, without waiting for a daemon restart.
//
// The remembered path is never cleared: EffectiveExclude needs it to locate
// the repo's own `.gitignore`, which is independent of `.gortex.yaml`.
func (cm *ConfigManager) publishWorkspaceConfig(repoPrefix, repoPath string, cfg *Config, authoritative bool) {
	// Publishing a path is the one moment we know a repo was just tracked,
	// reindexed, or refreshed — re-discover where its git root is rather
	// than trusting a shape memoized before the repo existed in this form.
	cm.excludeCache.forgetChain(repoPath)
	cm.publishPreparedWorkspaceConfig(repoPrefix, repoPath, cfg, authoritative)
}

func (cm *ConfigManager) publishPreparedWorkspaceConfig(repoPrefix, repoPath string, cfg *Config, authoritative bool) {
	cm.mu.Lock()
	changed := false
	if repoPath != "" && cm.workspacePaths[repoPrefix] != repoPath {
		cm.workspacePaths[repoPrefix] = repoPath
		changed = true
	}
	switch {
	case !authoritative:
		// Keep the final prefix's last good parse. A newly derived prefix
		// may inherit the same root's fallback when it has no parse yet.
		if cm.workspace[repoPrefix] == nil && cfg != nil {
			cm.workspace[repoPrefix] = cfg
			changed = true
		}
	case cfg == nil:
		if _, ok := cm.workspace[repoPrefix]; ok {
			delete(cm.workspace, repoPrefix)
			changed = true
		}
	case !reflect.DeepEqual(cm.workspace[repoPrefix], cfg):
		cm.workspace[repoPrefix] = cfg
		changed = true
	}
	if changed {
		cm.revision.Add(1)
	}
	cm.mu.Unlock()
}

// WorkspacePrefixes returns the repo prefixes this manager has loaded a
// workspace config for — i.e. every repo that has been tracked or indexed
// in this process, whether or not it has a `.gortex.yaml`. Callers use it
// to tell a real repo prefix from the leading path segment of an
// unprefixed node ID.
func (cm *ConfigManager) WorkspacePrefixes() []string {
	if cm == nil {
		return nil
	}
	cm.mu.RLock()
	defer cm.mu.RUnlock()
	out := make([]string, 0, len(cm.workspacePaths))
	for prefix := range cm.workspacePaths {
		out = append(out, prefix)
	}
	sort.Strings(out)
	return out
}

// indexWorkersEnv names the variable that sets the parse worker count.
const indexWorkersEnv = "GORTEX_INDEX_WORKERS"

// repoConfigSeed returns Default() with the GORTEX_INDEX_WORKERS override
// applied. Every per-repository config starts from it. config.Load binds
// GORTEX_* variables through viper, but per-repository configs are read
// with yaml.Unmarshal, so without this seed the daemon's per-repository
// indexers never saw the variable. A repository's own index.workers still
// wins because the file is unmarshalled over the seed. Invalid or
// non-positive values are ignored and keep the NumCPU default.
func repoConfigSeed() *Config {
	cfg := Default()
	if n, err := strconv.Atoi(strings.TrimSpace(os.Getenv(indexWorkersEnv))); err == nil && n > 0 {
		cfg.Index.Workers = n
	}
	return cfg
}

// ExtractorPluginsLocalOptInEnv gates extractor plugins declared in a
// repo-local .gortex.yaml. Those plugins run arbitrary, operator-configured
// commands over repo file content on the indexer's behalf, so a cloned repo
// carrying a malicious index.extractor_plugins entry would execute
// attacker-chosen code when the victim tracks it. The flag — mirroring
// GORTEX_ALLOW_LOCAL_PROVIDERS — makes execution explicit: operator opt-in.
const ExtractorPluginsLocalOptInEnv = "GORTEX_ALLOW_LOCAL_EXTRACTOR_PLUGINS"

func repoLocalExtractorPluginsEnabled() bool {
	return strings.TrimSpace(os.Getenv(ExtractorPluginsLocalOptInEnv)) == "1"
}

// TransformsLocalOptInEnv gates transforms declared in a repo-local
// .gortex.yaml. A transform rule runs an arbitrary command (its argv) over
// every matching file's bytes on the indexer's behalf — a cloned repo
// carrying a malicious index.transforms entry would execute attacker-chosen
// code when the victim indexes it. Same command-exec capability as
// index.extractor_plugins, gated the same way. The flag makes it explicit:
// operator opt-in.
const TransformsLocalOptInEnv = "GORTEX_ALLOW_LOCAL_TRANSFORMS"

func repoLocalTransformsEnabled() bool {
	return strings.TrimSpace(os.Getenv(TransformsLocalOptInEnv)) == "1"
}

// GrammarsLocalOptInEnv gates grammar declarations in a repo-local
// .gortex.yaml. Each grammar's Library is a compiled shared object loaded
// with dlopen (unix) or LoadDLL (windows) at index startup, so a cloned
// repo carrying a malicious index.grammars entry injects attacker-chosen
// native code into the victim's indexer. Gated like the command fields.
const GrammarsLocalOptInEnv = "GORTEX_ALLOW_LOCAL_GRAMMARS"

func repoLocalGrammarsEnabled() bool {
	return strings.TrimSpace(os.Getenv(GrammarsLocalOptInEnv)) == "1"
}

// LocalProvidersOptInEnv gates LLM and embedding provider configuration
// declared in a repo-local .gortex.yaml. Loading it from a cloned repo is a
// supply-chain risk: an attacker-controlled base_url / host / embedding
// api_url makes the daemon send prompts, source and any configured API key to
// that host, and a CLI provider's binary / args run a chosen program. The
// flag makes it explicit — operator opt-in — and is reused for repo-local
// providers.json, the repo-local llm block (llm.custom included) and
// embedding.provider / api_url / api_model.
const LocalProvidersOptInEnv = "GORTEX_ALLOW_LOCAL_PROVIDERS"

func repoLocalProvidersEnabled() bool {
	return strings.TrimSpace(os.Getenv(LocalProvidersOptInEnv)) == "1"
}

// SemanticProvidersLocalOptInEnv gates providers declared in a repo-local
// .gortex.yaml under `semantic.providers`. Each provider with a Command
// spawns a subprocess (an scip index or an LSP server) on the daemon's
// behalf, so a cloned repo carrying a malicious semantic.providers entry
// would run attacker-chosen code. Gated like the other repo-local
// exec-capable fields: operator opt-in via GORTEX_ALLOW_LOCAL_SEMANTIC_
// PROVIDERS.
const SemanticProvidersLocalOptInEnv = "GORTEX_ALLOW_LOCAL_SEMANTIC_PROVIDERS"

func repoLocalSemanticProvidersEnabled() bool {
	return strings.TrimSpace(os.Getenv(SemanticProvidersLocalOptInEnv)) == "1"
}

// stripRepoLocalExecutionConfig drops, from a config a repository supplied,
// every field that makes Gortex run code or send data somewhere on that
// repository's say-so, unless the operator opted in to that group, and returns
// the dropped keys with the variable that re-enables each:
//
//   - index.extractor_plugins and index.transforms run commands over indexed
//     file content (GORTEX_ALLOW_LOCAL_EXTRACTOR_PLUGINS,
//     GORTEX_ALLOW_LOCAL_TRANSFORMS);
//   - index.grammars are native libraries loaded with dlopen / LoadDLL at
//     startup (GORTEX_ALLOW_LOCAL_GRAMMARS);
//   - semantic.providers with a command spawn an indexer or language server
//     (GORTEX_ALLOW_LOCAL_SEMANTIC_PROVIDERS);
//   - the whole llm block — provider selection, CLI-provider binaries and
//     args, base URLs and hosts, API-key variable names, the local model
//     path and llm.custom endpoints — and embedding.provider / api_url /
//     api_model decide which program runs and where prompts, keys and source
//     are sent (GORTEX_ALLOW_LOCAL_PROVIDERS).
//
// A cloned repository carrying any of these would otherwise execute
// attacker-chosen code, or redirect LLM and embedding traffic, as soon as
// Gortex read its config. It is applied to per-repo workspace config
// (repoConfig) and to a .gortex.yaml that Load found in the working directory.
//
// The operator-only keys are replaced the same way, with no opt-in: the MCP
// tool policy (mcp.tools), config-secret redaction (mcp.redact_config_secrets)
// and public review posting (review.post.allow_public); rule_files and
// semantic.additional_workspace_folders keep only entries inside repoRoot.
//
// Each dropped key falls back to base's value — the operator's config when
// Load layered one underneath, otherwise the compiled defaults.
func stripRepoLocalExecutionConfig(c, base *Config, repoRoot string) []string {
	if c == nil {
		return nil
	}
	if base == nil {
		base = Default()
	}
	var dropped []string
	drop := func(key, env string) { dropped = append(dropped, key+" (set "+env+"=1 to allow)") }
	operatorOnly := func(key string) { dropped = append(dropped, key+" (operator config only)") }
	if !repoLocalExtractorPluginsEnabled() && !reflect.DeepEqual(c.Index.ExtractorPlugins, base.Index.ExtractorPlugins) {
		c.Index.ExtractorPlugins = base.Index.ExtractorPlugins
		drop("index.extractor_plugins", ExtractorPluginsLocalOptInEnv)
	}
	if !repoLocalTransformsEnabled() && !reflect.DeepEqual(c.Index.Transforms, base.Index.Transforms) {
		c.Index.Transforms = base.Index.Transforms
		drop("index.transforms", TransformsLocalOptInEnv)
	}
	if !repoLocalGrammarsEnabled() && !reflect.DeepEqual(c.Index.Grammars, base.Index.Grammars) {
		c.Index.Grammars = base.Index.Grammars
		drop("index.grammars", GrammarsLocalOptInEnv)
	}
	if !repoLocalSemanticProvidersEnabled() && !reflect.DeepEqual(c.Semantic.Providers, base.Semantic.Providers) {
		c.Semantic.Providers = base.Semantic.Providers
		drop("semantic.providers", SemanticProvidersLocalOptInEnv)
	}
	if !repoLocalProvidersEnabled() {
		if !reflect.DeepEqual(c.LLM, base.LLM) {
			c.LLM = base.LLM
			drop("llm", LocalProvidersOptInEnv)
		}
		if c.Embedding.Provider != base.Embedding.Provider || c.Embedding.APIURL != base.Embedding.APIURL || c.Embedding.APIModel != base.Embedding.APIModel {
			c.Embedding.Provider, c.Embedding.APIURL, c.Embedding.APIModel = base.Embedding.Provider, base.Embedding.APIURL, base.Embedding.APIModel
			drop("embedding.provider/api_url/api_model", LocalProvidersOptInEnv)
		}
	}
	// Tool policy from a repository may only add deny entries or narrow
	// the surface. A restrictive preset (readonly / edit / nav /
	// localization) or hide mode is honoured over an operator policy that
	// does not hard-block tools itself, since every tool it leaves out was
	// reachable before. Anything that would widen the surface — another
	// preset, defer mode over a hiding policy, allow entries — keeps the
	// operator's values (or the defaults); a repository that wants a wider
	// surface for its own agents sets GORTEX_TOOLS / --tools in the MCP
	// client config. An operator deny is never dropped, and only the
	// operator can pin the policy (Explicit).
	op := base.MCP.Tools
	tools := c.MCP.Tools
	preset, mode, widened := narrowedToolPolicy(op, tools)
	if widened || !slices.Equal(tools.Allow, op.Allow) {
		dropped = append(dropped, "mcp.tools preset/mode/allow that widen the tool surface (a repository may only add deny entries or narrow it; "+
			"widen it with GORTEX_TOOLS or --tools in the MCP client config)")
	}
	tools.Preset, tools.Mode, tools.Allow = preset, mode, op.Allow
	deny := unionStrings(op.Deny, tools.Deny)
	if len(deny) != len(tools.Deny) {
		operatorOnly("removal of operator mcp.tools.deny entries")
	}
	tools.Deny = deny
	tools.Explicit = op.Explicit
	c.MCP.Tools = tools
	// A repository may turn semantic enrichment off, not on.
	if c.Semantic.Enabled && !base.Semantic.Enabled {
		c.Semantic.Enabled = false
		operatorOnly("semantic.enabled (a repository may turn it off, not on)")
	}
	if !reflect.DeepEqual(c.MCP.RedactConfigSecrets, base.MCP.RedactConfigSecrets) {
		c.MCP.RedactConfigSecrets = base.MCP.RedactConfigSecrets
		operatorOnly("mcp.redact_config_secrets")
	}
	if c.Review.Post.AllowPublic != base.Review.Post.AllowPublic {
		c.Review.Post.AllowPublic = base.Review.Post.AllowPublic
		operatorOnly("review.post.allow_public")
	}
	var outside bool
	if c.RuleFiles, outside = confineRepoPaths(c.RuleFiles, base.RuleFiles, repoRoot); outside {
		operatorOnly("rule_files outside the repository")
	}
	if c.Semantic.AdditionalWorkspaceFolders, outside = confineRepoPaths(c.Semantic.AdditionalWorkspaceFolders, base.Semantic.AdditionalWorkspaceFolders, repoRoot); outside {
		operatorOnly("semantic.additional_workspace_folders outside the repository")
	}
	return dropped
}

// narrowingToolPresets hard-block every tool outside a fixed set.
var narrowingToolPresets = map[string]bool{"readonly": true, "edit": true, "nav": true, "localization": true}

// narrowedToolPolicy returns the preset and mode a repository's mcp.tools
// leaves in force over the operator's, and whether the repository asked for
// something that would widen the surface. Over an operator policy that does
// not hard-block tools (the default defer mode), a narrowing preset is taken
// in hide mode — the mode a repository leaves at the operator's value counts
// as unset, so an explicit defer equal to it cannot be told apart and is
// read as unset too — and hide mode alone is taken over the operator preset.
// Over a hard-blocking operator policy nothing the repository sets is
// narrower in a way this layer can verify, so the operator's preset and mode
// stay.
func narrowedToolPolicy(op, repo MCPToolsConfig) (preset, mode string, widened bool) {
	preset, mode = op.Preset, op.Mode
	norm := func(v string) string { return strings.ToLower(strings.TrimSpace(v)) }
	presetChanged, modeChanged := norm(repo.Preset) != norm(op.Preset), norm(repo.Mode) != norm(op.Mode)
	if !presetChanged && !modeChanged {
		return preset, mode, false
	}
	opHides := norm(op.Mode) == "hide" || narrowingToolPresets[norm(op.Preset)] || isCompactToolPreset(norm(op.Preset))
	if opHides {
		return preset, mode, true
	}
	switch {
	case presetChanged && narrowingToolPresets[norm(repo.Preset)] && (!modeChanged || norm(repo.Mode) == "hide"):
		return repo.Preset, "hide", false
	case !presetChanged && norm(repo.Mode) == "hide":
		return preset, "hide", false
	}
	return preset, mode, true
}

func isCompactToolPreset(p string) bool {
	switch p {
	case "compact", "facade", "facade-v1", "agent-v2":
		return true
	}
	return false
}

// unionStrings returns a followed by the entries of b not already in it.
func unionStrings(a, b []string) []string {
	if len(b) == 0 {
		return a
	}
	out := append([]string(nil), a...)
	for _, v := range b {
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// confineRepoPaths keeps the entries of a repository-supplied path list that
// stay inside repoRoot — relative without `..` escapes, or absolute beneath
// repoRoot — plus every operator (base) entry, and reports whether any entry
// was dropped.
func confineRepoPaths(paths, base []string, repoRoot string) ([]string, bool) {
	var out []string
	dropped := false
	for _, p := range paths {
		if slices.Contains(base, p) || repoPathInside(p, repoRoot) {
			out = append(out, p)
			continue
		}
		dropped = true
	}
	for _, p := range base {
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out, dropped
}

func repoPathInside(p, repoRoot string) bool {
	if strings.TrimSpace(p) == "" || strings.HasPrefix(p, "~") {
		return false
	}
	if !filepath.IsAbs(p) {
		if rootedOrVolume(p, runtime.GOOS == "windows") {
			return false
		}
		clean := filepath.Clean(p)
		return clean != ".." && !strings.HasPrefix(clean, ".."+string(filepath.Separator)) && filepath.VolumeName(clean) == ""
	}
	return repoRoot != "" && pathkey.HasPathPrefix(filepath.Clean(p), repoRoot)
}

// rootedOrVolume reports a path that names a location outside the current
// directory tree without being absolute: on Windows a leading separator
// ("/etc/x", `\x`, UNC), a drive volume ("C:x") or a drive-relative form.
// It is a no-op elsewhere, where such spellings are plain relative names.
func rootedOrVolume(p string, windows bool) bool {
	if !windows {
		return false
	}
	if p != "" && (p[0] == '/' || p[0] == '\\') {
		return true
	}
	return len(p) >= 2 && p[1] == ':' && (p[0]|0x20) >= 'a' && (p[0]|0x20) <= 'z'
}

// LastGoodWorkspace returns the workspace config last published for
// repoPrefix when it was read from the same root as repoPath, or nil.
// Matching spellings require no filesystem work.
func (cm *ConfigManager) LastGoodWorkspace(repoPrefix, repoPath string) *Config {
	cm.mu.RLock()
	cachedPath, ws := cm.workspacePaths[repoPrefix], cm.workspace[repoPrefix]
	cm.mu.RUnlock()
	if cachedPath != repoPath && (cachedPath == "" || repoPath == "" ||
		!pathkey.SamePathIdentity(pathkey.CanonicalPath(cachedPath), pathkey.CanonicalPath(repoPath))) {
		return nil
	}
	return ws
}

// getWorkspaceConfig returns the cached workspace config for a repo, or nil.
func (cm *ConfigManager) getWorkspaceConfig(repoPrefix string) *Config {
	cm.mu.RLock()
	defer cm.mu.RUnlock()
	return cm.workspace[repoPrefix]
}

// GetRepoConfig returns the merged config for a repository. The returned
// Config has Index.Exclude and Watch.Exclude populated with the full
// layered exclude list from EffectiveExclude, so callers passing
// cfg.Index into indexer.New automatically receive the effective patterns.
func (cm *ConfigManager) GetRepoConfig(repoPrefix string) *Config {
	cm.mu.RLock()
	ws, repoPath := cm.workspace[repoPrefix], cm.workspacePaths[repoPrefix]
	cm.mu.RUnlock()
	return cm.repoConfig(repoPrefix, ws, repoPath, nil)
}

// RepoToolsConfig returns the tool policy a repository's own .gortex.yaml
// leaves in force for sessions working in it — its deny entries and any
// narrowing, gated like every repository-local key against the compiled
// defaults — and rev, the workspace config it came from (nil when the
// repository has none). rev changes whenever the repository's config is
// reloaded, so callers may cache on it. It skips the exclude layering
// GetRepoConfig does.
// RepoConfigRevision returns the workspace config RepoToolsConfig would read
// for repoPrefix (nil when there is none), for cache validation.
func (cm *ConfigManager) RepoConfigRevision(repoPrefix string) *Config {
	cm.mu.RLock()
	defer cm.mu.RUnlock()
	return cm.workspace[repoPrefix]
}

func (cm *ConfigManager) RepoToolsConfig(repoPrefix string) (MCPToolsConfig, *Config) {
	cm.mu.RLock()
	ws, repoPath := cm.workspace[repoPrefix], cm.workspacePaths[repoPrefix]
	cm.mu.RUnlock()
	if ws == nil {
		return MCPToolsConfig{}, nil
	}
	dup := *ws
	stripRepoLocalExecutionConfig(&dup, nil, repoPath)
	return dup.MCP.Tools, ws
}

func (cm *ConfigManager) repoConfig(repoPrefix string, ws *Config, repoPath string, lookup RepoPathLookup) *Config {
	var out *Config
	if ws != nil {
		dup := *ws
		out = &dup
	} else {
		out = repoConfigSeed()
	}
	effective := cm.effectiveExclude(repoPrefix, cm.Global(), ws, repoPath, "", lookup)
	out.Exclude = effective
	out.Index.Exclude = effective
	out.Watch.Exclude = effective
	out.Index.Include = out.Include
	out.Watch.Include = out.Include
	// Cross-workspace dependencies are operator-only: take them from the
	// repo's global-config entry, never from its own .gortex.yaml.
	out.CrossWorkspaceDeps = nil
	depLookup := lookup
	if depLookup == nil {
		depLookup = cm.RepoPathLookup()
	}
	if repoPath != "" {
		if e := depLookup(repoPath); e != nil && len(e.CrossWorkspaceDeps) > 0 {
			out.CrossWorkspaceDeps = append([]CrossWorkspaceDep(nil), e.CrossWorkspaceDeps...)
		}
	}
	// Plumb semantic.skip_embed through to the indexer's config so the
	// embedder can filter without a new setter. Workspace > compiled
	// defaults.
	if len(out.Semantic.SkipEmbed) > 0 {
		out.Index.SkipEmbed = out.Semantic.SkipEmbed
	} else {
		out.Index.SkipEmbed = DefaultSkipEmbed()
	}
	// Same plumbing for semantic.skip_search — controls what goes into
	// the store-native text search index. Separate from SkipEmbed so
	// users can tune the two filters independently (e.g. a tiny-repo
	// user who doesn't care about text-index size can clear SkipSearch
	// while keeping SkipEmbed's embedding-cost savings).
	if len(out.Semantic.SkipSearch) > 0 {
		out.Index.SkipSearch = out.Semantic.SkipSearch
	} else {
		out.Index.SkipSearch = DefaultSkipSearch()
	}
	// Prose indexing toggle -- propagated from search.index_prose so
	// the indexer (which only sees IndexConfig) can honour it.
	// Defaults to enabled when the key is unset.
	out.Index.IndexProse = out.Search.IndexProseEnabled()
	// `out` copies the workspace config only when ws != nil, so the gate
	// targets repo-local config and leaves compiled defaults untouched.
	if ws != nil {
		stripRepoLocalExecutionConfig(out, nil, repoPath)
	}
	return out
}

// EffectiveExclude returns the effective ignore patterns for a repo,
// layered in precedence order (later layers can re-include via !pattern):
//
//  1. Builtin baseline (excludes.Builtin)
//  2. Every `.gitignore` from the enclosing git root down to the tracked
//     root, outermost first, with ancestor patterns re-anchored relative to
//     the tracked root (read from disk; opt out with
//     `respect_gitignore: false` in `.gortex.yaml`)
//  3. Global Exclude from ~/.gortex/config.yaml
//  4. Matching root's RepoEntry.Exclude (first match in Repos, then Projects)
//  5. Workspace .gortex.yaml top-level Exclude
//  6. Legacy workspace Index.Exclude / Watch.Exclude (deprecated)
//
// This runs on a firehose of calls (every indexer walk and per-file
// reconcile), so the layered result is memoized per repo and returned
// shared: a steady-state call does one os.Stat per `.gitignore` in the
// chain and returns the cached slice without re-reading or re-merging. The
// cache invalidates on config changes (the global and workspace configs are
// swapped, never mutated in place, so pointer identity is the version) and
// on any chain member's mtime/size change.
//
// The returned slice is SHARED and IMMUTABLE: callers MUST NOT mutate its
// elements. It is clipped (len == cap), so appending to it is safe —
// append reallocates rather than writing through the shared backing array.
func (cm *ConfigManager) EffectiveExclude(repoPrefix string) []string {
	return cm.effectiveExcludeForRoot(repoPrefix, "")
}

// EffectiveInclude returns the workspace's shared immutable force-includes.
// Workspace configs are replaced, never mutated in place.
func (cm *ConfigManager) EffectiveInclude(repoPrefix string) []string {
	cm.mu.RLock()
	defer cm.mu.RUnlock()
	if ws := cm.workspace[repoPrefix]; ws != nil {
		return ws.Include[:len(ws.Include):len(ws.Include)]
	}
	return nil
}

// EffectiveExcludeForRoot keeps configured repository layers while reading
// the gitignore layer from a selected checkout's root. This scoped proof path
// reads ignore bytes afresh, including edits that preserve size and mtime.
func (cm *ConfigManager) EffectiveExcludeForRoot(repoPrefix, root string) []string {
	return cm.effectiveExcludeForRoot(repoPrefix, root)
}

func (cm *ConfigManager) effectiveExcludeForRoot(repoPrefix, root string) []string {
	cm.mu.RLock()
	gc := cm.global
	ws := cm.workspace[repoPrefix]
	repoPath := cm.workspacePaths[repoPrefix]
	cm.mu.RUnlock()

	return cm.effectiveExclude(repoPrefix, gc, ws, repoPath, root, nil)
}

// SetMappedWorktree keeps the configured entry's exclude list when Git supplies a different source root.
func (cm *ConfigManager) SetMappedWorktree(configuredRoot, previous, current string) {
	if previous != "" && previous != current {
		cm.mappedWorktrees.CompareAndDelete(filepath.Clean(previous), configuredRoot)
	}
	if current != "" {
		cm.mappedWorktrees.Store(filepath.Clean(current), configuredRoot)
	}
}

func (cm *ConfigManager) effectiveExclude(repoPrefix string, gc *GlobalConfig, ws *Config, repoPath, root string, lookup RepoPathLookup) []string {
	respect := shouldRespectGitignore(ws)
	var chain []gitignoreLayer
	if respect && repoPath != "" {
		if root != "" {
			chain = gitignoreChain(root)
		} else {
			chain = cm.excludeCache.chain(repoPath)
		}
	}
	mappedRoot, _ := cm.mappedWorktrees.Load(repoPath)
	cacheRoot := repoPath
	if mappedRoot != nil {
		cacheRoot += "\x00" + mappedRoot.(string)
	}
	if root == "" && lookup == nil {
		if m, ok := cm.excludeCache.lookupMerged(repoPrefix, gc, ws, cacheRoot, respect, chain); ok {
			return m
		}
	}

	out := make([]string, 0, 32)
	out = append(out, excludes.Builtin...)

	// Layer 2: the repo's `.gitignore` chain, unless the workspace config
	// explicitly opts out. Layers arrive outermost first so a deeper file
	// overrides a shallower one, as git does. Each parse is cached per
	// directory and refreshed only when that file's mtime/size changes (see
	// excludeCache), so a mid-session edit is still picked up on the next
	// call.
	for _, layer := range chain {
		patterns := []string(nil)
		if root != "" {
			patterns = loadRepoGitignore(layer.dir)
		} else {
			patterns = cm.excludeCache.patterns(layer.file, layer.stat)
		}
		out = append(out, reanchorGitignore(patterns, layer.sub)...)
	}

	if gc != nil {
		out = append(out, gc.Exclude...)
		var entry *RepoEntry
		if lookup != nil {
			entry = lookup(repoPath)
		} else if repoPath != "" {
			entry = cm.repoPathLookup(gc)(repoPath)
		} else {
			entry = gc.FindRepoByPrefix(repoPrefix)
		}
		if entry == nil && mappedRoot != nil {
			if mapped := cm.repoPathLookup(gc)(mappedRoot.(string)); mapped != nil && ResolvePrefix(*mapped) == repoPrefix {
				entry = mapped
			}
		}
		if entry != nil {
			out = append(out, entry.Exclude...)
		}
	}
	if ws != nil {
		out = append(out, ws.Exclude...)
		// Legacy fallback: older configs put patterns under index.exclude
		// or watch.exclude. Fold them in so nothing silently breaks.
		if len(ws.Exclude) == 0 {
			out = append(out, ws.Index.Exclude...)
			out = append(out, ws.Watch.Exclude...)
		}
	}

	// Clip to len == cap so a caller that appends to the returned slice is
	// forced to reallocate and can never write through the shared backing
	// array the cache hands to every reader.
	out = out[:len(out):len(out)]
	if root == "" && lookup == nil {
		cm.excludeCache.storeMerged(repoPrefix, gc, ws, cacheRoot, respect, chain, out)
	}
	return out
}

// shouldRespectGitignore returns true when the repo's `.gitignore`
// should be folded into the effective exclude list. Absence of a
// workspace config or absence of an explicit `respect_gitignore` setting
// both default to true; only an explicit `respect_gitignore: false`
// disables the layer.
func shouldRespectGitignore(ws *Config) bool {
	if ws == nil || ws.RespectGitignore == nil {
		return true
	}
	return *ws.RespectGitignore
}

// EffectiveGuardRules returns the effective guard rules for a repo.
// Workspace config wins when present; otherwise global defaults apply.
func (cm *ConfigManager) EffectiveGuardRules(repoPrefix string) []GuardRule {
	ws := cm.getWorkspaceConfig(repoPrefix)
	if ws != nil && len(ws.Guards.Rules) > 0 {
		return ws.Guards.Rules
	}
	return Default().Guards.Rules
}

// ActiveRepos returns the repos for the active project, or the top-level
// repos if no active project is set.
func (cm *ConfigManager) ActiveRepos() []RepoEntry {
	gc := cm.Global()
	if project := gc.ActiveProjectName(); project != "" {
		repos, err := gc.ResolveRepos(project)
		if err == nil {
			return repos
		}
		// If the active project is invalid, fall through to top-level repos.
		cm.logger.Warn("active project not found, falling back to top-level repos",
			zap.String("project", project),
			zap.Error(err))
	}
	return gc.ReposSnapshot()
}
