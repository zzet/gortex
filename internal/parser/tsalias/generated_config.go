package tsalias

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/zzet/gortex/internal/gitcmd"
	"github.com/zzet/gortex/internal/gitstate"
)

// nuxtGeneratedImportList is Nuxt's generated auto-import declaration. It is
// named here rather than taken from nuxtimports: that package imports this
// one, and the path is the one stable name Nuxt writes.
const nuxtGeneratedImportList = ".nuxt/imports.d.ts"

// nuxtConfigNames are the files that mark a Nuxt project root.
var nuxtConfigNames = []string{
	"nuxt.config.ts", "nuxt.config.js", "nuxt.config.mts",
	"nuxt.config.mjs", "nuxt.config.cts", "nuxt.config.cjs",
}

// generatedConfigDomain versions the identity of the generated configs a
// committed build reads from the main checkout. Raising it rebuilds every
// view whose tree names such a file and leaves every other view's identity
// untouched: a tree that names none contributes nothing.
const generatedConfigDomain = "gortex.generated-config.v1"

// GeneratedInputs is what one committed build learned about the generated
// configs its tree names but does not hold.
//
// Files are the paths it considered, sorted, each with the content identity of
// the bytes it read from the main checkout, or gitstate.ReadAbsent when the
// file was not there. Reads holds those bytes, keyed by the same paths, so a
// later lookup in the same build uses the bytes that were hashed. A tree that
// names no such file leaves both empty, and Identity is empty with them: the
// build's existing identity is unchanged and an upgrade does not rebuild it.
type GeneratedInputs struct {
	Files map[string]string
	Reads map[string][]byte
}

// Identity is the path-and-content digest of Files, absence included. Empty
// when the build read nothing from the main checkout.
func (g GeneratedInputs) Identity() string {
	if len(g.Files) == 0 {
		return ""
	}
	names := make([]string, 0, len(g.Files))
	for rel := range g.Files {
		names = append(names, rel)
	}
	slices.Sort(names)
	h := sha256.New()
	write := func(s string) {
		var lenBuf [8]byte
		n := len(s)
		for i := range lenBuf {
			lenBuf[i] = byte(n >> (8 * i))
		}
		_, _ = h.Write(lenBuf[:])
		_, _ = h.Write([]byte(s))
	}
	write(generatedConfigDomain)
	for _, rel := range names {
		write(rel)
		write(g.Files[rel])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// GeneratedInputSpec is the static list of candidate generated config paths a
// committed tree names and does not hold, together with the supplying checkout.
// Caching this spec per immutable tree lets repeated identity checks skip
// reopening the git tree when a tree names no candidates, while still checking
// current git ignore status and live bytes when it does.
type GeneratedInputSpec struct {
	Main  string
	Paths []string
}

// Read checks which candidate paths in s are currently ignored by git in s.Main
// and reads the live bytes for each ignored path, recording gitstate.ReadAbsent
// when a file is not present. A tracked file or one no ignore rule covers is
// omitted so uncommitted work cannot leak into a committed view.
func (s GeneratedInputSpec) Read() GeneratedInputs {
	if s.Main == "" || len(s.Paths) == 0 {
		return GeneratedInputs{}
	}
	ignored := gitIgnoredPaths(s.Main, s.Paths)
	var active []string
	for _, rel := range s.Paths {
		if ignored[rel] {
			active = append(active, rel)
		}
	}
	if len(active) == 0 {
		return GeneratedInputs{}
	}
	inputs := GeneratedInputs{
		Files: make(map[string]string, len(active)),
		Reads: make(map[string][]byte, len(active)),
	}
	for _, rel := range active {
		data, found := readCheckoutFile(s.Main, rel)
		if found {
			inputs.Files[rel] = gitstate.BlobSHA256(data)
			inputs.Reads[rel] = data
		} else {
			inputs.Files[rel] = gitstate.ReadAbsent
		}
	}
	return inputs
}

// ReadGeneratedInputSpec inspects committed once and returns the candidate
// generated config paths it names but does not hold, bound to repoDir's main
// checkout. Only paths that stay inside the repository are included, and a
// linked worktree resolves against its main checkout. It does not consult git
// check-ignore because ignore status can change while the tree stays the same;
// Read checks current git status before reading bytes.
func ReadGeneratedInputSpec(repoDir string, committed Tree) GeneratedInputSpec {
	if repoDir == "" || committed == nil {
		return GeneratedInputSpec{}
	}
	main := gitstate.LinkedCheckoutMain(repoDir)
	if main == "" {
		main = repoDir
	}
	needed := generatedPathsNamed(committed)
	if len(needed) == 0 {
		return GeneratedInputSpec{}
	}
	return GeneratedInputSpec{Main: main, Paths: needed}
}

// ReadGeneratedInputs is checkoutGeneratedFiles for a caller outside the
// package: the indexer, which lays the result over the committed tree.
func ReadGeneratedInputs(repoDir string, committed Tree) GeneratedInputs {
	return checkoutGeneratedFiles(repoDir, committed)
}

// checkoutGeneratedFiles reads, once, the generated configs a committed tree
// names by a relative path and does not itself hold, plus the generated Nuxt
// import list beside a Nuxt config.
func checkoutGeneratedFiles(repoDir string, committed Tree) GeneratedInputs {
	return ReadGeneratedInputSpec(repoDir, committed).Read()
}

// generatedPathsNamed lists the relative configs the committed tree names and
// does not hold, plus each Nuxt project's generated import list. Scope configs
// and the parents they extend or reference are both consulted, so a generated
// file named only through another generated file is still found. The result is
// sorted and holds each path once.
func generatedPathsNamed(committed Tree) []string {
	seen := map[string]bool{}
	var configs []string
	committed.Files(func(rel string) {
		if isNuxtConfig(rel) {
			configs = append(configs, rel)
			return
		}
		if !IsScopeConfig(rel) && !isGeneratedConfigPath(rel) {
			return
		}
		configs = append(configs, rel)
	})
	slices.Sort(configs)
	var needed []string
	add := func(rel string) {
		if rel == "" || seen[rel] || !filepath.IsLocal(filepath.FromSlash(rel)) {
			return
		}
		seen[rel] = true
		if _, ok := committed.Read(rel); ok {
			return // the tree holds it; nothing is read from disk
		}
		if isGeneratedConfigPath(rel) || isNuxtImportListPath(rel) {
			needed = append(needed, rel)
		}
	}
	for _, rel := range configs {
		if isNuxtConfig(rel) {
			add(path.Join(path.Dir(rel), nuxtGeneratedImportList))
			continue
		}
		data, ok := committed.Read(rel)
		if !ok {
			add(rel)
			continue
		}
		doc := new(configDocument)
		if json.Unmarshal(stripJSONC(data), doc) != nil {
			continue
		}
		for _, parent := range relativeConfigPaths(doc.Extends, path.Dir(rel)) {
			add(ensureJSONSuffix(parent))
		}
		for _, ref := range referencePaths(doc.References, path.Dir(rel)) {
			add(ref)
		}
	}
	slices.Sort(needed)
	return needed
}

// ensureJSONSuffix appends .json unless the path already ends in it, matching
// the suffix the alias reader tries for an extensionless parent.
func ensureJSONSuffix(rel string) string {
	if strings.HasSuffix(rel, ".json") {
		return rel
	}
	return rel + ".json"
}

// isNuxtConfig reports a committed nuxt.config.* at the root of a project.
func isNuxtConfig(rel string) bool {
	return slices.Contains(nuxtConfigNames, path.Base(rel))
}

// isNuxtImportListPath reports Nuxt's generated auto-import list.
func isNuxtImportListPath(rel string) bool {
	return rel == nuxtGeneratedImportList || strings.HasSuffix(rel, "/"+nuxtGeneratedImportList)
}

// isGeneratedConfigPath reports a config a generator writes and a project
// gitignores: SvelteKit's tsconfig, or one of Nuxt's generated tsconfigs.
func isGeneratedConfigPath(rel string) bool {
	base := path.Base(rel)
	switch path.Base(path.Dir(rel)) {
	case ".svelte-kit":
		return base == "tsconfig.json"
	case ".nuxt":
		return strings.HasPrefix(base, "tsconfig") && strings.HasSuffix(base, ".json")
	}
	return false
}

type ignoreCacheKey struct {
	repoDir  string
	pathsKey string
}

type fileStamp struct {
	exists  bool
	size    int64
	modNano int64
	mode    os.FileMode
}

type ignoreCacheEntry struct {
	watchPaths []string
	stamps     []fileStamp
	ignored    map[string]bool
}

const maxIgnoreCacheEntries = 1024

var (
	ignoreCacheMu sync.RWMutex
	ignoreCache   = make(map[ignoreCacheKey]ignoreCacheEntry)
)

func statIgnoreFile(p string) (fileStamp, bool) {
	info, err := os.Stat(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fileStamp{}, true
		}
		return fileStamp{}, false
	}
	return fileStamp{
		exists:  true,
		size:    info.Size(),
		modNano: info.ModTime().UnixNano(),
		mode:    info.Mode(),
	}, true
}

func captureFileStamps(paths []string) ([]fileStamp, bool) {
	stamps := make([]fileStamp, len(paths))
	for i, p := range paths {
		s, ok := statIgnoreFile(p)
		if !ok {
			return nil, false
		}
		stamps[i] = s
	}
	return stamps, true
}

func ignoreWatchPaths(repoDir string, rels []string) ([]string, bool) {
	if os.Getenv("GIT_INDEX_FILE") != "" {
		return nil, false
	}
	common := gitstate.CheckoutCommonDir(repoDir)
	if common == "" {
		return nil, false
	}
	seen := map[string]bool{}
	var paths []string
	add := func(p string) {
		if p != "" && !seen[p] {
			seen[p] = true
			paths = append(paths, p)
		}
	}
	add(filepath.Join(common, "index"))
	add(filepath.Join(common, "info", "exclude"))
	add(filepath.Join(common, "config"))
	for _, rel := range rels {
		dir := path.Dir(rel)
		for {
			if dir == "." || dir == "/" || dir == "" {
				add(filepath.Join(repoDir, ".gitignore"))
				break
			}
			add(filepath.Join(repoDir, filepath.FromSlash(dir), ".gitignore"))
			next := path.Dir(dir)
			if next == dir {
				break
			}
			dir = next
		}
	}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		add(filepath.Join(xdg, "git", "ignore"))
	} else if home, err := os.UserHomeDir(); err == nil && home != "" {
		add(filepath.Join(home, ".config", "git", "ignore"))
	}
	if globalCfg := os.Getenv("GIT_CONFIG_GLOBAL"); globalCfg != "" && globalCfg != "/dev/null" {
		add(globalCfg)
	}
	slices.Sort(paths)
	return paths, true
}

func storeIgnoreCache(key ignoreCacheKey, watchPaths []string, stamps []fileStamp, ignored map[string]bool) {
	ignoreCacheMu.Lock()
	if len(ignoreCache) >= maxIgnoreCacheEntries {
		clear(ignoreCache)
	}
	ignoreCache[key] = ignoreCacheEntry{
		watchPaths: watchPaths,
		stamps:     stamps,
		ignored:    maps.Clone(ignored),
	}
	ignoreCacheMu.Unlock()
}

// gitIgnoredPaths asks git which of rels the checkout at repoDir ignores.
// A path git does not ignore — a tracked file, or one no rule covers — is
// left out, and so is every path when git cannot answer: a tracked file the
// commit lacks must stay missing. Results are memoized while the index and
// relevant ignore files keep the same stat stamps so repeated ready reads
// do not spawn git check-ignore.
func gitIgnoredPaths(repoDir string, rels []string) map[string]bool {
	ignored := map[string]bool{}
	if repoDir == "" || len(rels) == 0 {
		return ignored
	}
	watchPaths, watchable := ignoreWatchPaths(repoDir, rels)
	var (
		key    ignoreCacheKey
		before []fileStamp
	)
	if watchable {
		sorted := slices.Clone(rels)
		slices.Sort(sorted)
		key = ignoreCacheKey{repoDir: repoDir, pathsKey: strings.Join(sorted, "\x00")}
		if stamps, ok := captureFileStamps(watchPaths); ok {
			before = stamps
			ignoreCacheMu.RLock()
			entry, hit := ignoreCache[key]
			ignoreCacheMu.RUnlock()
			if hit && slices.Equal(entry.watchPaths, watchPaths) && slices.Equal(entry.stamps, stamps) {
				return maps.Clone(entry.ignored)
			}
		} else {
			watchable = false
		}
	}
	var stdin bytes.Buffer
	for _, rel := range rels {
		stdin.WriteString(rel)
		stdin.WriteByte(0)
	}
	var stdout bytes.Buffer
	err := gitcmd.RunCommand(context.Background(), repoDir,
		[]string{"check-ignore", "-z", "--stdin"},
		func(cmd *exec.Cmd) {
			cmd.Stdin = &stdin
			cmd.Stdout = &stdout
		})
	var exitErr *exec.ExitError
	cacheable := err == nil || (errors.As(err, &exitErr) && exitErr.ExitCode() == 1)
	if err != nil {
		if watchable && cacheable {
			storeIgnoreCache(key, watchPaths, before, ignored)
		}
		return ignored
	}
	for _, rel := range bytes.Split(stdout.Bytes(), []byte{0}) {
		if len(rel) > 0 {
			ignored[string(rel)] = true
		}
	}
	if watchable && cacheable {
		storeIgnoreCache(key, watchPaths, before, ignored)
	}
	return ignored
}

// Overlay serves a committed tree with generated files laid over it. A path
// in reads is answered from those bytes and every other path from the tree.
func Overlay(tree Tree, reads map[string][]byte) Tree {
	if tree == nil || len(reads) == 0 {
		return tree
	}
	return overlayTree{Tree: tree, reads: reads}
}

// overlayTree serves a committed tree with the generated files the main
// checkout supplied laid over it. A path in reads is answered from those
// bytes — the bytes that were hashed — and every other path from the tree.
// Exists and Files agree with Read, so multi-target alias probes and
// discovery-based loaders such as nuxtimports.LoadTree see the generated files.
type overlayTree struct {
	Tree
	reads map[string][]byte
}

func (t overlayTree) Files(visit func(string)) {
	if visit == nil {
		return
	}
	seen := make(map[string]bool, len(t.reads))
	t.Tree.Files(func(rel string) {
		seen[rel] = true
		visit(rel)
	})
	var extra []string
	for rel := range t.reads {
		if !seen[rel] {
			extra = append(extra, rel)
		}
	}
	slices.Sort(extra)
	for _, rel := range extra {
		visit(rel)
	}
}

func (t overlayTree) Read(rel string) ([]byte, bool) {
	if data, ok := t.reads[rel]; ok {
		return data, true
	}
	return t.Tree.Read(rel)
}

func (t overlayTree) Exists(rel string) bool {
	if _, ok := t.reads[rel]; ok {
		return true
	}
	return t.Tree.Exists(rel)
}

// readCheckoutFile reads one repo-relative file from root, refusing a path
// that leaves the repository. found is false when the file is absent or
// unreadable; the caller records that absence.
func readCheckoutFile(root, rel string) ([]byte, bool) {
	if root == "" || !filepath.IsLocal(filepath.FromSlash(rel)) {
		return nil, false
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, false
	}
	defer dir.Close()
	data, err := dir.ReadFile(filepath.FromSlash(rel))
	if err != nil {
		return nil, false
	}
	return data, true
}
