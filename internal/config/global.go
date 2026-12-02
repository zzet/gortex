package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/go-viper/mapstructure/v2"
	"github.com/google/renameio"
	"gopkg.in/yaml.v3"

	"github.com/zzet/gortex/internal/llm"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/platform"
)

var (
	// globalConfigMu serialises in-memory repository-list mutations with Save,
	// so concurrent tracker workers cannot race each other or YAML snapshots.
	globalConfigMu sync.Mutex
	// globalConfigWriteFile is a test seam around atomic replacement. Production
	// always points at renameio.WriteFile.
	globalConfigWriteFile = renameio.WriteFile

	// projectNameRe matches valid project names: alphanumeric, hyphens, underscores.
	projectNameRe = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
)

// RepoEntry defines a repository in the config.
type RepoEntry struct {
	Path string `mapstructure:"path" yaml:"path"`
	Name string `mapstructure:"name" yaml:"name,omitempty"`
	Ref  string `mapstructure:"ref"  yaml:"ref,omitempty"`
	// Exclude adds repo-specific ignore patterns layered on top of the
	// global Exclude list (gitignore semantics).
	Exclude []string `mapstructure:"exclude" yaml:"exclude,omitempty"`
	// Workspace is an optional override for the workspace slug, set in
	// the user's global config when the repo itself has no
	// `.gortex.yaml::workspace` (or when the user wants to override
	// one — e.g. tracking an OSS repo without leaving an artifact in
	// it). Wins over `.gortex.yaml::workspace`. Falls through to the
	// default (repo prefix) when both are empty.
	Workspace string `mapstructure:"workspace" yaml:"workspace,omitempty"`
	// Project is the matching override for the project slug. Same
	// precedence rules as Workspace.
	Project string `mapstructure:"project" yaml:"project,omitempty"`
	// CrossWorkspaceDeps is the operator-owned list of opt-in dependencies from
	// this repo's workspace into others. A repository's own .gortex.yaml cannot
	// declare them: they widen what the repo's workspace may resolve against,
	// so only this config may.
	CrossWorkspaceDeps []CrossWorkspaceDep `mapstructure:"cross_workspace_deps" yaml:"cross_workspace_deps,omitempty"`
	// AsWorktree is a transient track-time directive (the `--as-worktree`
	// flag), never persisted: when set, a linked git worktree of an
	// already-tracked repo is registered as an INDEPENDENT instance under
	// a derived `<base>@<tag>` prefix instead of coalescing into the
	// canonical checkout. The decision is recorded by persisting the
	// derived prefix into Name, so this flag does not need to round-trip.
	AsWorktree bool `mapstructure:"-" yaml:"-"`
	// Force is a transient track-time directive (never persisted): when set it
	// overrides the home / filesystem-root safety guard so a deliberately
	// chosen root location is tracked anyway.
	Force bool `mapstructure:"-" yaml:"-"`
	// AllowBroadRoot is the persisted operator opt-in that lets this entry be
	// a root the safety guard otherwise refuses — the filesystem root, a
	// drive root, the home directory, or a non-repository ancestor of home.
	// `gortex track --force` writes it, and warmup honours it, since Force
	// itself is never persisted. Agent sessions can neither set it nor rely
	// on it.
	AllowBroadRoot bool `mapstructure:"allow_broad_root" yaml:"allow_broad_root,omitempty"`
}

// ProjectConfig defines a named project grouping repos.
type ProjectConfig struct {
	Repos []RepoEntry `mapstructure:"repos" yaml:"repos"`
}

// GlobalConfig is the user-level config at ~/.gortex/config.yaml.
type GlobalConfig struct {
	Edit          EditConfig               `mapstructure:"edit" yaml:"edit,omitempty"`
	Projects      map[string]ProjectConfig `mapstructure:"projects"       yaml:"projects,omitempty"`
	Repos         []RepoEntry              `mapstructure:"repos"          yaml:"repos,omitempty"`
	ActiveProject string                   `mapstructure:"active_project" yaml:"active_project,omitempty"`
	// Exclude is the user-level ignore list layered above the builtin
	// baseline and below per-RepoEntry / workspace lists.
	Exclude []string `mapstructure:"exclude" yaml:"exclude,omitempty"`

	// LLM is the user-level local-LLM service config (`llm.model:` etc.).
	// Merged into the repo-local Config.LLM at daemon startup via
	// MergeLLMInto — local non-zero fields win, global fills the rest.
	// Lets users keep model paths and tuning in one place across repos
	// without duplicating an `llm:` block in every `.gortex.yaml`.
	LLM llm.Config `mapstructure:"llm" yaml:"llm,omitempty"`

	// Embedding is the user-level semantic-search config (`embedding.provider:`
	// etc.). Merged into the repo-local Config.Embedding at daemon startup via
	// MergeEmbeddingInto — local non-zero fields win, global fills the rest —
	// so an `embedding:` block can live in ~/.gortex/config.yaml and apply
	// across repos instead of being duplicated in every `.gortex.yaml`.
	Embedding EmbeddingConfig `mapstructure:"embedding" yaml:"embedding,omitempty"`

	// Daemon carries policy for the long-running daemon process itself —
	// settings that govern the shared background service rather than any
	// single workspace. Lives in the user-level config for that reason.
	Daemon DaemonConfig `mapstructure:"daemon" yaml:"daemon,omitempty"`

	// MCP carries machine-level client startup policy. It intentionally lives
	// in the user config rather than a repo's .gortex.yaml: checked-in content
	// must not be able to authorize extra in-process servers on the machine.
	MCP GlobalMCPConfig `mapstructure:"mcp" yaml:"mcp,omitempty"`
	// Review holds the user-level review settings that a repository's own
	// config may not set: today only review.post.allow_public.
	Review GlobalReviewConfig `mapstructure:"review" yaml:"review,omitempty"`

	// Agents carries policy for the agent files Gortex generates.
	Agents AgentsConfig `mapstructure:"agents" yaml:"agents,omitempty"`

	// configPath stores the file path used for Save(). Set by LoadGlobal or SetConfigPath.
	configPath string `yaml:"-"`
	// repoRevision invalidates ConfigManager's root lookup after list edits.
	repoRevision uint64
}

// AgentsConfig is the `agents:` block in ~/.gortex/config.yaml.
type AgentsConfig struct {
	// AutoRefresh, when false, stops a new binary from rewriting the agent
	// files an older one generated. Stale files are still detected and
	// reported by `gortex doctor`. Unset means on.
	AutoRefresh *bool `mapstructure:"auto_refresh" yaml:"auto_refresh,omitempty"`
}

// AutoRefreshEnabled reports the effective agents.auto_refresh value.
func (a AgentsConfig) AutoRefreshEnabled() bool {
	return a.AutoRefresh == nil || *a.AutoRefresh
}

// DaemonConfig is the `daemon:` block in ~/.gortex/config.yaml.
type DaemonConfig struct {
	// MemoryLimit is the standing soft memory limit (the Go runtime's
	// SetMemoryLimit) applied at daemon boot, written as a human size —
	// "4GiB", "2048MiB", "2G" — or "off" / "0" to disable it. Empty
	// applies the built-in default policy (a fraction of host RAM, clamped
	// to a sane band). The GORTEX_DAEMON_MEMLIMIT env var overrides this,
	// and a runtime-honored GOMEMLIMIT overrides both.
	MemoryLimit string `mapstructure:"memory_limit" yaml:"memory_limit,omitempty"`

	// HTTPAddr is the TCP listen address for the daemon HTTP surface
	// (/mcp + /v1), resolved at startup. Empty leaves HTTP disabled unless
	// overridden by GORTEX_DAEMON_HTTP_ADDR; a non-empty --http-addr flag
	// overrides both. Non-loopback binds require an auth token.
	HTTPAddr string `mapstructure:"http_addr" yaml:"http_addr,omitempty"`

	// LogMaxSize is the daemon log rotation threshold in MB (default 50).
	// Zero disables rotation and keeps logging to stderr. Pointers distinguish
	// an omitted value from an explicit zero.
	LogMaxSize *int `mapstructure:"log_max_size" yaml:"log_max_size,omitempty"`
	// LogMaxBackups is the number of rotated logs to retain (default 3,
	// minimum 1). Smaller values warn and use the default.
	LogMaxBackups *int `mapstructure:"log_max_backups" yaml:"log_max_backups,omitempty"`
}

// GlobalMCPConfig is the `mcp:` block in ~/.gortex/config.yaml. It contains
// machine-level permissions for MCP client processes, distinct from the
// repo-local MCP server settings in Config.MCP.
type GlobalMCPConfig struct {
	// AllowEmbedded permits `gortex mcp` to start a private in-process server
	// when the shared daemon is unavailable. It is off by default so multiple
	// MCP clients cannot silently build duplicate indexes.
	AllowEmbedded bool `mapstructure:"allow_embedded" yaml:"allow_embedded,omitempty"`
	// Tools is the operator's MCP tool policy (preset / mode / allow /
	// deny). Load layers it under the platform .gortex.yaml: that file's
	// fields win, deny entries from both are kept, and setting it pins the
	// policy the same way an operator .gortex.yaml does.
	Tools MCPToolsConfig `mapstructure:"tools" yaml:"tools,omitempty"`
}

// MergeLLMInto layers a repo-local llm.Config over the global user
// config: each zero-valued field of local is filled from gc.LLM,
// per provider sub-block. Local non-zero values always win — including
// an explicit per-repo override of an inherited global model path.
// Safe to call on a nil receiver (returns local unchanged), so daemon
// startup paths don't need separate nil-checks for the global config.
//
// The local provider's model path additionally gets `~/` expanded
// against $HOME so users can write portable paths in either config.
func (gc *GlobalConfig) MergeLLMInto(local llm.Config) llm.Config {
	if gc != nil {
		local = local.MergedWith(gc.LLM)
	}
	local.Local.Model = expandHome(local.Local.Model)
	return local
}

// MergeEmbeddingInto layers a repo-local EmbeddingConfig over the global user
// config: each zero-valued field of local is filled from gc.Embedding, so an
// `embedding:` block in ~/.gortex/config.yaml applies across repos while any
// per-repo `.gortex.yaml` value still wins. Enabled is a tri-state pointer, so
// a local nil (unset) inherits the global toggle. Safe on a nil receiver.
func (gc *GlobalConfig) MergeEmbeddingInto(local EmbeddingConfig) EmbeddingConfig {
	if gc == nil {
		return local
	}
	g := gc.Embedding
	if local.Enabled == nil {
		local.Enabled = g.Enabled
	}
	if local.Provider == "" {
		local.Provider = g.Provider
	}
	if local.APIURL == "" {
		local.APIURL = g.APIURL
	}
	if local.APIModel == "" {
		local.APIModel = g.APIModel
	}
	if local.MaxSymbols == 0 {
		local.MaxSymbols = g.MaxSymbols
	}
	if local.ChunkThresholdLines == 0 {
		local.ChunkThresholdLines = g.ChunkThresholdLines
	}
	if local.ChunkWindowLines == 0 {
		local.ChunkWindowLines = g.ChunkWindowLines
	}
	if local.APIConcurrency == 0 {
		local.APIConcurrency = g.APIConcurrency
	}
	if local.Variant == "" {
		local.Variant = g.Variant
	}
	return local
}

// GlobalReviewConfig is the review block of ~/.gortex/config.yaml.
type GlobalReviewConfig struct {
	Post GlobalReviewPostConfig `mapstructure:"post" yaml:"post,omitempty"`
}

// GlobalReviewPostConfig carries review.post.allow_public: posting review
// comments to public / fork pull requests.
type GlobalReviewPostConfig struct {
	AllowPublic bool `mapstructure:"allow_public" yaml:"allow_public,omitempty"`
}

// knownGlobalTopLevelKeys is the set of top-level keys LoadGlobal understands.
// Anything else in ~/.gortex/config.yaml is silently dropped by yaml.Unmarshal,
// so UnknownGlobalKeys surfaces it for a startup warning.
var knownGlobalTopLevelKeys = map[string]bool{
	"projects": true, "repos": true, "active_project": true,
	"exclude": true, "llm": true, "embedding": true, "mcp": true,
	"daemon": true, "review": true,
}

// UnknownGlobalKeys returns the top-level keys present in the global config file
// that gortex does not recognise — e.g. an `embedding:` block placed under the
// wrong nesting, or a typo. It never fails: a missing or unparseable file yields
// no keys, so forward compatibility (an older binary reading a newer config) is
// preserved. Pass a path to override the default ~/.gortex/config.yaml.
func UnknownGlobalKeys(configPath ...string) []string {
	path := DefaultGlobalConfigPath()
	if len(configPath) > 0 && configPath[0] != "" {
		path = configPath[0]
	}
	return unknownTopLevelKeysIn(path, knownGlobalTopLevelKeys)
}

// UnknownWorkspaceKeys returns the dotted paths of keys present in the
// repo-level `.gortex.yaml` at path that gortex does not recognise — at
// any depth, so `index.ignore` (a typo for the real index.exclude) is
// caught, not just a misplaced top-level block. The key set is not
// maintained by hand: it is the mapstructure tag tree of config.Config,
// validated via mapstructure metadata. It never fails: a missing
// or unparseable file yields no keys, so forward compatibility is
// preserved and the parse failure is reported through the
// malformed-config warning instead.
func UnknownWorkspaceKeys(path string) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return unknownWorkspaceKeys(data)
}

func unknownWorkspaceKeys(data []byte) []string {
	var raw map[string]any
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil
	}
	md := &mapstructure.Metadata{}
	dec, derr := mapstructure.NewDecoder(&mapstructure.DecoderConfig{
		Result:   Default(),
		Metadata: md,
		TagName:  "mapstructure",
	})
	if derr != nil {
		return nil
	}
	if err := dec.Decode(raw); err != nil && len(md.Unused) == 0 {
		// The decode failed (e.g. a type error such as
		// `index: {workers: lots, ignore: [x]}`) before unused-key
		// accounting produced anything — yield no keys and let the
		// malformed-config warning report the file instead of guessing
		// at a partial key list.
		return nil
	}
	if len(md.Unused) == 0 {
		return nil
	}
	sort.Strings(md.Unused)
	return md.Unused
}

// unknownTopLevelKeysIn reads the YAML file at path and returns its
// top-level keys that are not in the known set, sorted. Read and parse
// errors yield no keys — the caller is expected to report the parse
// failure through its own channel.
func unknownTopLevelKeysIn(path string, known map[string]bool) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var top map[string]any
	if err := yaml.Unmarshal(data, &top); err != nil {
		return nil
	}
	var unknown []string
	for k := range top {
		if !known[k] {
			unknown = append(unknown, k)
		}
	}
	sort.Strings(unknown)
	return unknown
}

// expandHome resolves a leading `~/` in a path against $HOME so users
// can write portable model paths in their global config. No-op when
// the path is empty, absolute without `~`, or `~` is not the first
// character. Returns the input unchanged on any os.UserHomeDir error.
func expandHome(p string) string {
	if p == "" || !strings.HasPrefix(p, "~") {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return p
	}
	if p == "~" {
		return home
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(home, p[2:])
	}
	return p
}

// DefaultGlobalConfigPath returns the default path: ~/.gortex/config.yaml,
// or the $XDG_CONFIG_HOME equivalent when that variable is set.
//
// Resolved fresh on every call so HOME / XDG_CONFIG_HOME changes (notably
// t.Setenv in tests) take effect. A previous version cached this with
// sync.Once, which made the first caller win for the lifetime of the
// process — any subsequent test that flipped HOME silently ended up
// writing into the developer's real config.
func DefaultGlobalConfigPath() string {
	return filepath.Join(platform.ConfigDir(), "config.yaml")
}

// LoadGlobal reads the global config from ~/.gortex/config.yaml.
// If the file does not exist, it returns an empty GlobalConfig (no error).
// If configPath is empty, the default path is used.
func LoadGlobal(configPath ...string) (*GlobalConfig, error) {
	path := DefaultGlobalConfigPath()
	if len(configPath) > 0 && configPath[0] != "" {
		path = configPath[0]
	}

	gc := &GlobalConfig{
		configPath: path,
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			// Absent GlobalConfig is not an error — return empty struct.
			return gc, nil
		}
		return nil, fmt.Errorf("reading global config: %w", err)
	}

	if err := yaml.Unmarshal(data, gc); err != nil {
		return nil, fmt.Errorf("parsing global config: %w", err)
	}

	if _, err := gc.Edit.AckMode(); err != nil {
		return nil, err
	}
	gc.configPath = path
	return gc, nil
}

// SetConfigPath overrides the file path used by Save().
func (gc *GlobalConfig) SetConfigPath(path string) {
	gc.configPath = path
}

// ConfigPath returns the file path used by Save().
func (gc *GlobalConfig) ConfigPath() string {
	if gc.configPath == "" {
		return DefaultGlobalConfigPath()
	}
	return gc.configPath
}

// Save writes the GlobalConfig to disk, creating the directory if needed.
// Uses a file-level mutex to prevent concurrent writes.
func (gc *GlobalConfig) Save() error {
	globalConfigMu.Lock()
	defer globalConfigMu.Unlock()
	gc.repoRevision++
	return saveGlobalConfigLocked(gc)
}

func saveGlobalConfigLocked(gc *GlobalConfig) error {
	path := gc.ConfigPath()
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("creating config directory %s: %w", dir, err)
	}
	data, err := yaml.Marshal(gc)
	if err != nil {
		return fmt.Errorf("marshaling global config: %w", err)
	}
	if err := globalConfigWriteFile(path, data, 0600); err != nil {
		return fmt.Errorf("writing global config to %s: %w", path, err)
	}
	return nil
}

// Validate checks the GlobalConfig for:
// - Duplicate Repo_Prefix values across top-level repos and all projects
// - Invalid project name format
// - Conflicting name overrides for shared repos across projects
func (gc *GlobalConfig) Validate() error {
	var errs []string

	// Check project name format.
	for name := range gc.Projects {
		if !projectNameRe.MatchString(name) {
			errs = append(errs, fmt.Sprintf(
				"invalid project name %q: must contain only alphanumeric characters, hyphens, or underscores", name))
		}
	}

	// Check duplicate prefixes across top-level repos.
	if dupErrs := checkDuplicatePrefixes(gc.Repos); len(dupErrs) > 0 {
		errs = append(errs, dupErrs...)
	}

	// Check duplicate prefixes within each project.
	for projName, proj := range gc.Projects {
		if dupErrs := checkDuplicatePrefixes(proj.Repos); len(dupErrs) > 0 {
			for _, e := range dupErrs {
				errs = append(errs, fmt.Sprintf("project %q: %s", projName, e))
			}
		}
	}

	// Check conflicting name overrides for shared repos across projects.
	if conflictErrs := checkConflictingNameOverrides(gc.Projects); len(conflictErrs) > 0 {
		errs = append(errs, conflictErrs...)
	}

	if len(errs) > 0 {
		return fmt.Errorf("config validation failed:\n  - %s", strings.Join(errs, "\n  - "))
	}
	return nil
}

// ResolvePrefix returns the effective Repo_Prefix for a RepoEntry.
// If Name is set, it is used directly. Otherwise, the prefix is derived
// from the last path component.
func ResolvePrefix(entry RepoEntry) string {
	if entry.Name != "" {
		return entry.Name
	}
	return filepath.Base(entry.Path)
}

// AllRepoEntries snapshots every configured entry: top-level repos first, then
// each project's repos in project-name order. It is the same set the root
// lookup resolves operator overrides from.
func (gc *GlobalConfig) AllRepoEntries() []RepoEntry {
	if gc == nil {
		return nil
	}
	globalConfigMu.Lock()
	defer globalConfigMu.Unlock()
	entries := append([]RepoEntry(nil), gc.Repos...)
	for _, name := range sortedProjectNames(gc) {
		entries = append(entries, gc.Projects[name].Repos...)
	}
	return entries
}

// ReposSnapshot returns a copy of the top-level tracked-repo list taken
// under the same mutex that serialises AddRepo / RemoveRepo / Save, for
// readers that may run concurrently with repository removal (UntrackRepo
// edits the live slice in place).
func (gc *GlobalConfig) ReposSnapshot() []RepoEntry {
	if gc == nil {
		return nil
	}
	globalConfigMu.Lock()
	defer globalConfigMu.Unlock()
	return append([]RepoEntry(nil), gc.Repos...)
}

// ConfiguredRepoRoots snapshots every configured repository root, including
// project entries and roots not yet registered by warmup. It is a declaration
// inventory for guidance, not evidence that a graph or checkout is admitted.
func (gc *GlobalConfig) ConfiguredRepoRoots() []string {
	if gc == nil {
		return nil
	}
	globalConfigMu.Lock()
	entries := gc.repoEntriesLocked()
	globalConfigMu.Unlock()
	seen := make(map[string]bool, len(entries))
	var roots []string
	for _, entry := range entries {
		root := strings.TrimSpace(entry.Path)
		if root != "" && !seen[root] {
			roots = append(roots, root)
			seen[root] = true
		}
	}
	sort.Strings(roots)
	return roots
}

// FindRepoByPrefix searches top-level Repos and all Projects for an entry
// whose ResolvePrefix matches. Returns nil when no entry matches.
func (gc *GlobalConfig) FindRepoByPrefix(prefix string) *RepoEntry {
	if gc == nil {
		return nil
	}
	for i := range gc.Repos {
		if ResolvePrefix(gc.Repos[i]) == prefix {
			return &gc.Repos[i]
		}
	}
	for _, proj := range gc.Projects {
		for i := range proj.Repos {
			if ResolvePrefix(proj.Repos[i]) == prefix {
				return &proj.Repos[i]
			}
		}
	}
	return nil
}

// FindRepoByPath searches top-level Repos and all Projects for the given root.
// Callers that know the loaded root must not take settings from a prefix collision.
func (gc *GlobalConfig) FindRepoByPath(root string) *RepoEntry {
	if gc == nil || root == "" {
		return nil
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil
	}
	var canonical string
	matches := func(path string) bool {
		entryAbs, _ := filepath.Abs(path)
		if pathkey.SamePathIdentity(entryAbs, abs) {
			return true
		}
		if canonical == "" {
			canonical = pathkey.CanonicalPath(root)
		}
		return pathkey.SamePathIdentity(pathkey.CanonicalPath(path), canonical)
	}
	for i := range gc.Repos {
		if matches(gc.Repos[i].Path) {
			return &gc.Repos[i]
		}
	}
	for _, proj := range gc.Projects {
		for i := range proj.Repos {
			if matches(proj.Repos[i].Path) {
				return &proj.Repos[i]
			}
		}
	}
	return nil
}

// RepoPathLookup reads repository overrides from a fixed configuration snapshot.
type RepoPathLookup func(root string) *RepoEntry

// SnapshotRepoPaths canonicalizes configured roots once for a multi-repository pass.
func (gc *GlobalConfig) SnapshotRepoPaths() RepoPathLookup {
	return gc.snapshotRepoPaths(pathkey.CanonicalPath)
}

func (gc *GlobalConfig) snapshotRepoPaths(canonicalize func(string) string) RepoPathLookup {
	globalConfigMu.Lock()
	entries := gc.repoEntriesLocked()
	globalConfigMu.Unlock()
	return gc.repoPathLookup(entries, canonicalize)
}

func (gc *GlobalConfig) repoEntriesLocked() []RepoEntry {
	if gc == nil {
		return nil
	}
	entries := append([]RepoEntry(nil), gc.Repos...)
	for _, project := range gc.Projects {
		entries = append(entries, project.Repos...)
	}
	return entries
}

// RepoPathSnapshot shares canonical roots and entry lookups for one config revision.
// Known roots need no filesystem work. Unknown roots use the caller's fallback.
type RepoPathSnapshot struct {
	Lookup         RepoPathLookup
	canonicalRoots map[string]string
	prefixCounts   map[string]int
}

// IsOnlyRepoForPrefix recognizes an unambiguous configured owner. Derived
// instance prefixes still need the ownership resolver's workspace checks.
func (s *RepoPathSnapshot) IsOnlyRepoForPrefix(prefix, root string) bool {
	if strings.Contains(prefix, "@") || s.prefixCounts[prefix] != 1 {
		return false
	}
	entry := s.Lookup(root)
	return entry != nil && ResolvePrefix(*entry) == prefix
}

func (s *RepoPathSnapshot) CanonicalRoot(root string, canonicalize func(string) string) string {
	if canonical, ok := s.canonicalRoots[root]; ok {
		return canonical
	}
	return canonicalize(root)
}

func (gc *GlobalConfig) repoPathLookup(entries []RepoEntry, canonicalize func(string) string) RepoPathLookup {
	return gc.repoPathSnapshot(entries, canonicalize).Lookup
}

func (gc *GlobalConfig) repoPathSnapshot(entries []RepoEntry, canonicalize func(string) string) *RepoPathSnapshot {
	type repoRoot struct {
		path  string
		entry RepoEntry
	}
	// CanonicalPath has already cleaned paths and normalized volumes. Fold
	// Unicode and case for bucketing, then retain SamePathIdentity's file
	// check within each bucket for case-sensitive mounts.
	lookupKey := func(root string) string {
		root = pathkey.Normalize(root)
		if pathkey.CaseInsensitivePaths {
			root = strings.ToLower(root)
		}
		return root
	}
	roots := make(map[string][]repoRoot)
	canonicalRoots := make(map[string]string)
	prefixCounts := make(map[string]int)
	if gc != nil {
		for _, entry := range entries {
			prefixCounts[ResolvePrefix(entry)]++
			root := canonicalize(entry.Path)
			canonicalRoots[entry.Path] = root
			canonicalRoots[root] = root
			key := lookupKey(root)
			roots[key] = append(roots[key], repoRoot{root, entry})
		}
	}
	snapshot := &RepoPathSnapshot{canonicalRoots: canonicalRoots, prefixCounts: prefixCounts}
	snapshot.Lookup = func(root string) *RepoEntry {
		if canonical, ok := canonicalRoots[root]; ok {
			root = canonical
		} else {
			root = pathkey.CanonicalPath(root)
		}
		candidates := roots[lookupKey(root)]
		for i := range candidates {
			if pathkey.SamePathIdentity(candidates[i].path, root) {
				return &candidates[i].entry
			}
		}
		globalConfigMu.Lock()
		defer globalConfigMu.Unlock()
		if entry := gc.FindRepoByPath(root); entry != nil {
			copy := *entry
			return &copy
		}
		return nil
	}
	return snapshot
}

// checkDuplicatePrefixes returns errors for any duplicate Repo_Prefix values.
func checkDuplicatePrefixes(entries []RepoEntry) []string {
	seen := make(map[string]string) // prefix → first path
	var errs []string
	for _, e := range entries {
		prefix := ResolvePrefix(e)
		if firstPath, ok := seen[prefix]; ok {
			errs = append(errs, fmt.Sprintf(
				"duplicate repo prefix %q: %s and %s", prefix, firstPath, e.Path))
		} else {
			seen[prefix] = e.Path
		}
	}
	return errs
}

// checkConflictingNameOverrides checks that shared repos (same absolute path)
// across different projects don't have conflicting name overrides.
func checkConflictingNameOverrides(projects map[string]ProjectConfig) []string {
	// Map: absolute path → map[project name] → name override
	type nameInfo struct {
		project string
		name    string
	}
	pathNames := make(map[string][]nameInfo)

	for projName, proj := range projects {
		for _, entry := range proj.Repos {
			absPath := normalizePath(entry.Path)
			pathNames[absPath] = append(pathNames[absPath], nameInfo{
				project: projName,
				name:    ResolvePrefix(entry),
			})
		}
	}

	var errs []string
	for absPath, infos := range pathNames {
		if len(infos) < 2 {
			continue
		}
		// Check if all resolved names are the same.
		firstName := infos[0].name
		for _, info := range infos[1:] {
			if info.name != firstName {
				errs = append(errs, fmt.Sprintf(
					"conflicting name overrides for repo %s: project %q uses %q, project %q uses %q",
					absPath, infos[0].project, firstName, info.project, info.name))
			}
		}
	}
	return errs
}

// normalizePath attempts to resolve a path to absolute for comparison.
// If resolution fails, the original path is returned.
func normalizePath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	return abs
}

// AddRepo adds a repository entry to the top-level repos list.
// Relative paths are resolved to absolute. Duplicate paths are skipped.
func (gc *GlobalConfig) AddRepo(entry RepoEntry) error {
	globalConfigMu.Lock()
	defer globalConfigMu.Unlock()

	absPath, err := filepath.Abs(entry.Path)
	if err != nil {
		return fmt.Errorf("resolving path %s: %w", entry.Path, err)
	}
	entry.Path = absPath

	// Check for duplicate path. Compare on folded identity so a
	// case-only or Unicode-normalisation variant of an already-tracked
	// directory on a case-insensitive filesystem is recognised as the
	// same repo. The existing entry's stored Path spelling is preserved
	// as the identity anchor — we never append a second entry for it.
	for i, existing := range gc.Repos {
		existingAbs := normalizePath(existing.Path)
		if pathkey.SamePathIdentity(existingAbs, absPath) {
			// Already tracked. A forced re-track still records its broad-root
			// opt-in on the existing entry, or the next warmup refuses it.
			if entry.AllowBroadRoot && !existing.AllowBroadRoot {
				gc.Repos[i].AllowBroadRoot = true
				gc.repoRevision++
			}
			return nil
		}
	}

	gc.Repos = append(gc.Repos, entry)
	gc.repoRevision++
	return nil
}

// RemoveRepo removes a repository entry from the top-level repos list by path.
// The path is resolved to absolute for comparison.
func (gc *GlobalConfig) RemoveRepo(path string) error {
	removed, err := gc.RemoveRepoIfPresent(path)
	if err != nil {
		return err
	}
	if !removed {
		return fmt.Errorf("repository not found: %s", path)
	}
	return nil
}

// RemoveRepoIfPresent removes a repository entry when it exists. Unlike
// RemoveRepo, absence is a successful no-op so crash-recovery cleanup can be
// replayed without weakening RemoveRepo's caller-visible not-found contract.
func (gc *GlobalConfig) RemoveRepoIfPresent(path string) (bool, error) {
	globalConfigMu.Lock()
	defer globalConfigMu.Unlock()

	absPath, err := filepath.Abs(path)
	if err != nil {
		return false, fmt.Errorf("resolving path %s: %w", path, err)
	}

	targetInfo, targetStatErr := os.Stat(absPath)
	for i, entry := range gc.Repos {
		entryAbs := normalizePath(entry.Path)
		matched := pathkey.SamePathIdentity(entryAbs, absPath)
		if !matched && targetStatErr == nil {
			if entryInfo, statErr := os.Stat(entryAbs); statErr == nil {
				matched = os.SameFile(entryInfo, targetInfo)
			}
		}
		if matched {
			gc.Repos = append(gc.Repos[:i], gc.Repos[i+1:]...)
			gc.repoRevision++
			return true, nil
		}
	}
	return false, nil
}

// RemoveRepoAndSaveIfPresent removes a repository from a candidate copy,
// atomically replaces the config file, and publishes the in-memory list only
// after that durable write succeeds. A failed write therefore retains both
// control-plane representations for an idempotent cleanup retry.
func (gc *GlobalConfig) RemoveRepoAndSaveIfPresent(path string) (bool, error) {
	globalConfigMu.Lock()
	defer globalConfigMu.Unlock()

	absPath, err := filepath.Abs(path)
	if err != nil {
		return false, fmt.Errorf("resolving path %s: %w", path, err)
	}
	targetInfo, targetStatErr := os.Stat(absPath)
	matches := func(entry RepoEntry) bool {
		entryAbs := normalizePath(entry.Path)
		if pathkey.SamePathIdentity(entryAbs, absPath) {
			return true
		}
		if targetStatErr != nil {
			return false
		}
		entryInfo, statErr := os.Stat(entryAbs)
		return statErr == nil && os.SameFile(entryInfo, targetInfo)
	}
	removeMatches := func(entries []RepoEntry) ([]RepoEntry, bool) {
		if entries == nil {
			return nil, false
		}
		kept := make([]RepoEntry, 0, len(entries))
		removed := false
		for _, entry := range entries {
			if matches(entry) {
				removed = true
				continue
			}
			kept = append(kept, entry)
		}
		return kept, removed
	}

	// Build a fully detached candidate: project values contain slices, and a
	// shallow map copy would let a failed write mutate the live intent anyway.
	candidate := *gc
	candidate.Repos, _ = removeMatches(gc.Repos)
	if gc.Projects != nil {
		candidate.Projects = make(map[string]ProjectConfig, len(gc.Projects))
		for name, project := range gc.Projects {
			project.Repos, _ = removeMatches(project.Repos)
			candidate.Projects[name] = project
		}
	}
	removed := len(candidate.Repos) != len(gc.Repos)
	if !removed {
		for name, project := range gc.Projects {
			if len(candidate.Projects[name].Repos) != len(project.Repos) {
				removed = true
				break
			}
		}
	}
	if !removed {
		return false, nil
	}
	if err := saveGlobalConfigLocked(&candidate); err != nil {
		return false, err
	}
	gc.Repos = candidate.Repos
	gc.Projects = candidate.Projects
	gc.repoRevision++
	return true, nil
}

// DedupeRepos removes tracked-repo entries that name the same directory as
// an earlier entry but differ only in path spelling — letter case or
// Unicode normalisation — on a case-insensitive filesystem. It is the
// startup-healing pass for configs that already accumulated a duplicate
// (issue #270): before folding was applied, two casings of one directory
// could each become a tracked entry, flipping the daemon into multi-repo
// mode and desyncing the graph.
//
// The FIRST entry for each directory is kept: it is the oldest and the one
// whose repo prefix most likely already owns the indexed graph. Later
// duplicates are returned so the caller can log which spelling was dropped
// and persist the cleaned list. A surviving entry's stored Path is never
// rewritten — its spelling is identity-bearing.
func (gc *GlobalConfig) DedupeRepos() (removed []RepoEntry) {
	globalConfigMu.Lock()
	defer globalConfigMu.Unlock()
	if len(gc.Repos) < 2 {
		return nil
	}
	kept := make([]RepoEntry, 0, len(gc.Repos))
	for _, entry := range gc.Repos {
		entryAbs := normalizePath(entry.Path)
		dup := false
		for _, k := range kept {
			if pathkey.SamePathIdentity(normalizePath(k.Path), entryAbs) {
				dup = true
				break
			}
		}
		if dup {
			removed = append(removed, entry)
			continue
		}
		kept = append(kept, entry)
	}
	if len(removed) == 0 {
		return nil
	}
	gc.Repos = kept
	gc.repoRevision++
	return removed
}

// ResolveRepos returns the effective repo list for a given project name.
// If projectName is empty, it returns the top-level repos list.
// Otherwise it tries two complementary resolution strategies in order:
//
//  1. Top-level Projects map: gc.Projects[projectName].Repos. This is the
//     "explicit project definition" form.
//  2. Per-repo annotations: every gc.Repos[i] whose Project field equals
//     projectName. This is the "flat repos list with project: <slug> tags"
//     form, which is what users get when they run `gortex track --project`.
//
// Strategy 1 wins when both are populated for the same name, preserving
// the existing precedence so users who define a project explicitly are
// not surprised by per-repo annotations bleeding in.
//
// Returns the "project not found" error only when both strategies yield
// zero entries.
func (gc *GlobalConfig) ResolveRepos(projectName string) ([]RepoEntry, error) {
	if projectName == "" {
		return gc.Repos, nil
	}

	if proj, ok := gc.Projects[projectName]; ok {
		return proj.Repos, nil
	}

	// Fall back to per-repo Project annotations on the flat repos list.
	var tagged []RepoEntry
	for _, entry := range gc.Repos {
		if entry.Project == projectName {
			tagged = append(tagged, entry)
		}
	}
	if len(tagged) > 0 {
		return tagged, nil
	}

	available := make([]string, 0, len(gc.Projects))
	for name := range gc.Projects {
		available = append(available, name)
	}
	return nil, fmt.Errorf("project not found: %q (available: %s)",
		projectName, strings.Join(available, ", "))
}
