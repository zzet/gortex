package indexer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/excludes"
	"github.com/zzet/gortex/internal/pathguard"
)

var ErrSourceSearchBudget = errors.New("source search resource budget exceeded")

// DecodeSourceSearchText uses the indexer's built-in encoding policy while
// preserving binary assets. Text search reads accepted source bytes, so it
// does not run configured commands or other parser-specific transforms.
func (idx *Indexer) DecodeSourceSearchText(path string, src []byte) []byte {
	if idx.transforms != nil {
		for _, transform := range idx.transforms.transforms {
			if decoder, ok := transform.(utf16DecodeTransform); ok && decoder.matches(path) {
				return decodeUTF16Source(src)
			}
		}
	}
	return src
}

// SourceSearchFileEntry is one admitted current source: its slash-separated
// path relative to the checkout root and the size the walk already observed.
// The size is the admission decision's evidence, never authority to read past
// the shared source-search byte bound; readers recheck it on the opened handle.
type SourceSearchFileEntry struct {
	Path string
	Size int64
}

// CurrentSourceSearchFiles enumerates admitted current source paths. It is
// CurrentSourceSearchFileEntries without the sizes, retained for callers that
// only need the path list.
func (idx *Indexer) CurrentSourceSearchFiles(ctx context.Context, root string, allow, allowDir func(string) bool, maxFiles int, patterns []string) ([]string, error) {
	entries, err := idx.CurrentSourceSearchFileEntries(ctx, root, allow, allowDir, maxFiles, patterns)
	if err != nil {
		return nil, err
	}
	files := make([]string, len(entries))
	for i, entry := range entries {
		files[i] = entry.Path
	}
	return files, nil
}

// CurrentSourceSearchFileEntries enumerates admitted current sources without a
// graph route, returning the size the walk already obtained for each. Config,
// content and size exclusions are the indexer's, while ignore files are read
// from this checkout rather than cached from its canonical sibling. Scope is
// applied before reading sources and before any result limit.
func (idx *Indexer) CurrentSourceSearchFileEntries(ctx context.Context, root string, allow, allowDir func(string) bool, maxFiles int, patterns []string) ([]SourceSearchFileEntry, error) {
	ignores := excludes.NewHierarchicalWithDiagnostics(root, dirIgnoreFiles, func(dir string, m *excludes.Matcher) {
		idx.warnExcludedNegationsAt(m, dir)
	})
	matcher := idx.sourceSearchMatcher(patterns)
	content := idx.newContentAdmissionGate()
	untracked := idx.newUntrackedAssetGate(ctx, root)
	var files []SourceSearchFileEntry
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if entry.IsDir() && allowDir != nil && !allowDir(filepath.ToSlash(rel)) {
			return filepath.SkipDir
		}
		if entry.IsDir() {
			// An excluded folder stays open only when an include reopens it
			// or it is an ancestor of an anchored literal include.
			// Git metadata and agent state remain closed.
			if shouldPruneDir(path, root, matcher, ignores) {
				return filepath.SkipDir
			}
			return nil
		}
		// The scope is far cheaper than the exclusion rules, so a search of
		// one file does not run the rules on the rest of its folder.
		if allow != nil && !allow(filepath.ToSlash(rel)) {
			return nil
		}
		if (pathExclusionRules{flat: matcher, perFolder: ignores, parentsOpen: true}).match(path, root, false) {
			return nil
		}
		if pathguard.SymlinkEscapes(path, root) {
			return nil
		}
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		adm := idx.admitUnexcludedWalkFile(path, info.Size())
		if !adm.admit {
			return nil
		}
		if _, skip := content.skip(adm.lang, info.Size()); skip {
			return nil
		}
		if _, skip := untracked.skip(adm.lang, path); skip {
			return nil
		}
		if maxFiles > 0 && len(files) >= maxFiles {
			return fmt.Errorf("%w: %d admitted files", ErrSourceSearchBudget, maxFiles)
		}
		files = append(files, SourceSearchFileEntry{Path: filepath.ToSlash(rel), Size: info.Size()})
		return nil
	})
	return files, err
}

// SourceSearchAdmission applies the disk corpus policy to individual source
// search candidates while reusing the walk's matchers and admission gates.
type SourceSearchAdmission struct {
	idx            *Indexer
	root           string
	allow          func(string) bool
	allowDir       func(string) bool
	matcher        *excludes.Matcher
	ignores        *excludes.Hierarchical
	content        *contentAdmissionGate
	untracked      *untrackedAssetGate
	untrackedReady bool
}

// NewSourceSearchAdmission creates a reusable per-file admission check with
// the same rules as CurrentSourceSearchFileEntries.
func (idx *Indexer) NewSourceSearchAdmission(root string, allow, allowDir func(string) bool, patterns []string) *SourceSearchAdmission {
	return &SourceSearchAdmission{
		idx:      idx,
		root:     root,
		allow:    allow,
		allowDir: allowDir,
		matcher:  idx.sourceSearchMatcher(patterns),
		ignores: excludes.NewHierarchicalWithDiagnostics(root, dirIgnoreFiles, func(dir string, m *excludes.Matcher) {
			idx.warnExcludedNegationsAt(m, dir)
		}),
		content: idx.newContentAdmissionGate(),
	}
}

// Admit applies the indexer's source-search corpus policy to one relative file.
func (a *SourceSearchAdmission) Admit(ctx context.Context, rel string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	relPath := filepath.FromSlash(rel)
	if relPath == "" || relPath == "." || !filepath.IsLocal(relPath) {
		return false, nil
	}
	rel = filepath.ToSlash(filepath.Clean(relPath))
	if a.allow != nil && !a.allow(rel) {
		return false, nil
	}
	abs := filepath.Join(a.root, filepath.FromSlash(rel))

	dirRel := filepath.Dir(filepath.FromSlash(rel))
	for dirRel != "." {
		if a.allowDir != nil && !a.allowDir(filepath.ToSlash(dirRel)) {
			return false, nil
		}
		parent := filepath.Dir(dirRel)
		if parent == dirRel {
			break
		}
		dirRel = parent
	}

	if sourceSearchExcluded(a.matcher, a.ignores, a.root, abs, false) {
		return false, nil
	}
	if pathguard.SymlinkEscapes(abs, a.root) {
		return false, nil
	}
	info, err := os.Stat(abs)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, nil
	}

	adm := a.idx.admitUnexcludedWalkFile(abs, info.Size())
	if !adm.admit {
		return false, nil
	}
	if _, skip := a.content.skip(adm.lang, info.Size()); skip {
		return false, nil
	}
	if a.content != nil && a.content.classes[adm.lang] != "" && !a.untrackedReady {
		a.untracked = a.idx.newUntrackedAssetGate(ctx, a.root)
		a.untrackedReady = true
	}
	if a.untracked != nil {
		if _, skip := a.untracked.skip(adm.lang, abs); skip {
			return false, nil
		}
	}
	return true, nil
}

// sourceSearchExcluded applies the index walk's exclusion rules
// (shouldExcludeRules) to a source-search candidate, so search_text admits
// exactly what the index would: no .git content, only the MCP config files in
// the agent-config folders that hold one (never the checkouts under
// .claude/worktrees/), and the layered config excludes and per-folder ignore
// files on top.
func sourceSearchExcluded(matcher *excludes.Matcher, ignores *excludes.Hierarchical, root, path string, isDir bool) bool {
	return shouldExcludeRules(path, root, isDir, matcher, ignores)
}

// TreeSearchAdmission returns a path gate with a shebang probe size and a content gate for committed bytes.
func (idx *Indexer) TreeSearchAdmission(cfg *config.IndexConfig) (func(string, int64) (bool, int64), func(string, []byte) bool) {
	policy := &Indexer{rootPath: idx.rootPath, warningRoot: idx.rootPath, repoPrefix: idx.repoPrefix,
		registry: idx.registry, transforms: idx.transforms, logger: idx.logger}
	if cfg != nil {
		policy.config = *cfg
	} else {
		idx.excludeMu.Lock()
		policy.config = idx.config
		idx.excludeMu.Unlock()
	}
	matcher := policy.newExcludeMatcher(policy.config.Exclude)
	gate := policy.newContentAdmissionGate()
	abs := func(rel string) string { return filepath.Join(policy.rootPath, filepath.FromSlash(rel)) }
	// Ignore files, links and nested checkouts on disk belong to the working copy, not the tree.
	admitPath := func(rel string, size int64) (bool, int64) {
		path := abs(rel)
		if size == 0 || (policy.config.MaxFileSize > 0 && size > policy.config.MaxFileSize) ||
			shouldExcludeRules(path, policy.rootPath, false, matcher, nil) {
			return false, 0
		}
		if _, ok := policy.registry.DetectLanguage(path); ok || policy.transforms.languageFor(path) != "" {
			return true, 0
		}
		// Unknown suffixes can carry a shebang too.
		return true, sniffPrefixBytes
	}
	admitContent := func(rel string, content []byte) bool {
		if len(content) == 0 {
			return false
		}
		lang, ok := policy.effectiveLanguage(abs(rel), content)
		if !ok {
			return false
		}
		_, skip := gate.skip(lang, int64(len(content)))
		return !skip
	}
	return admitPath, admitContent
}

// AdmitSourceSearchBuffer applies the same corpus policy to overlay-only files.
func (idx *Indexer) AdmitSourceSearchBuffer(ctx context.Context, root, path string, content []byte, patterns []string) bool {
	matcher := idx.sourceSearchMatcher(patterns)
	if sourceSearchExcluded(matcher, excludes.NewHierarchicalWithDiagnostics(root, dirIgnoreFiles, func(dir string, m *excludes.Matcher) {
		idx.warnExcludedNegationsAt(m, dir)
	}), root, path, false) {
		return false
	}
	lang, ok := idx.effectiveLanguage(path, content)
	if !ok || (idx.config.MaxFileSize > 0 && int64(len(content)) > idx.config.MaxFileSize) {
		return false
	}
	if _, skip := idx.newContentAdmissionGate().skip(lang, int64(len(content))); skip {
		return false
	}
	if _, skip := idx.newUntrackedAssetGate(ctx, root).skip(lang, path); skip {
		return false
	}
	return true
}

func (idx *Indexer) sourceSearchMatcher(patterns []string) *excludes.Matcher {
	if patterns == nil {
		return idx.excludeMatcher()
	}
	idx.excludeMu.Lock()
	includes, cached := idx.config.Include, idx.sourceSearchCompiled
	current := cached != nil &&
		sameImmutableExcludeSnapshot(idx.sourceSearchPatterns, patterns) &&
		sameImmutableExcludeSnapshot(idx.sourceSearchIncludes, includes)
	idx.excludeMu.Unlock()
	if current {
		return cached
	}
	// Compiled outside excludeMu so other searches do not wait. The matcher is
	// stored with the lists it came from, so a later change is still noticed.
	compiled := idx.compileExcludeMatcher(patterns, includes)
	idx.excludeMu.Lock()
	defer idx.excludeMu.Unlock()
	if !sameImmutableExcludeSnapshot(idx.config.Include, includes) {
		// The include list changed while compiling: keep any newer entry.
		return compiled
	}
	idx.sourceSearchPatterns = patterns
	idx.sourceSearchIncludes = includes
	idx.sourceSearchCompiled = compiled
	return compiled
}

// SourceSearchPolicyExcludes tests a spelling, not the existence of a file.
// Use only the selected checkout's flat policy: loading per-directory ignores
// for a caller-supplied path would probe directories the walk never admitted.
func (idx *Indexer) SourceSearchPolicyExcludes(root, relPath string, patterns []string) bool {
	abs, ok := absWithinRoot(root, relPath)
	if !ok || idx == nil {
		return false
	}
	matcher := idx.sourceSearchMatcher(patterns)
	// Agent config exceptions distinguish allowed folders from allowed files.
	if excludes.InAgentConfigDir(relPath) {
		return sourceSearchExcluded(matcher, nil, root, abs, excludes.IsAgentConfigMCPDir(relPath))
	}
	// A scope can name a directory even without a trailing slash. Unlike a
	// watcher deciding whether to suppress an event, either rule is relevant.
	return sourceSearchExcluded(matcher, nil, root, abs, false) || sourceSearchExcluded(matcher, nil, root, abs, true)
}

// PendingSourceSearchPathFilter applies the source-search exclusion rules to
// already committed pending paths. Parser/language/extraction limits do not
// hide their current text when a graph projection was refused. The returned
// request-local predicate shares one ignore hierarchy, never a new cache.
func (idx *Indexer) PendingSourceSearchPathFilter(root string, patterns []string) func(string) bool {
	matcher := idx.sourceSearchMatcher(patterns)
	ignores := excludes.NewHierarchicalWithDiagnostics(root, dirIgnoreFiles, func(dir string, rules *excludes.Matcher) {
		idx.warnExcludedNegationsAt(rules, dir)
	})
	return func(path string) bool { return !sourceSearchExcluded(matcher, ignores, root, path, false) }
}
