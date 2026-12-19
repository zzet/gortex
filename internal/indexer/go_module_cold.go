package indexer

import (
	"os"
	"path/filepath"
	"time"

	"github.com/zzet/gortex/internal/resolver"
)

// goModuleSnapshotView is the immutable view of the tracked Go module state
// returned by goModuleSnapshotView. Maps are shared read-only; a new snapshot
// replaces them rather than mutating in place.
type goModuleSnapshotView struct {
	modules               map[string]string
	generation            uint64
	replacements          map[string][]resolver.GoModuleReplacement
	roots                 map[string]string
	replacementGeneration uint64
}

type goModuleColdModuleEntry struct {
	stamp          goModuleFileStamp
	stampedAt      time.Time
	module         string
	baseGeneration uint64
	merged         map[string]string
}

type goModuleColdReplacementEntry struct {
	stamp                 goModuleFileStamp
	stampedAt             time.Time
	replacementGeneration uint64
	merged                map[string][]resolver.GoModuleReplacement
}

// goModuleColdCache owns the cold lookup state for one indexer's resolver.
// A resolver lookup always describes one repository's current prefix and
// root, so retention dies with that indexer rather than accumulating every
// checkout ever seen in a long-lived MultiIndexer. Resolver.refreshGoModules
// invokes both callbacks under the resolver lock; no extra lock is needed.
type goModuleColdCache struct {
	prefix        string
	root          string
	module        goModuleColdModuleEntry
	moduleOK      bool
	replacement   goModuleColdReplacementEntry
	replacementOK bool
}

func (c *goModuleColdCache) reset(prefix, root string) {
	if c.prefix == prefix && c.root == root {
		return
	}
	*c = goModuleColdCache{prefix: prefix, root: root}
}

func (c *goModuleColdCache) clearModule() {
	c.module = goModuleColdModuleEntry{}
	c.moduleOK = false
}

func (c *goModuleColdCache) clearReplacement() {
	c.replacement = goModuleColdReplacementEntry{}
	c.replacementOK = false
}

func (c *goModuleColdCache) storeModule(stamp goModuleFileStamp, stampedAt time.Time, module string, baseGeneration uint64, merged map[string]string) {
	c.module = goModuleColdModuleEntry{
		stamp:          stamp,
		stampedAt:      stampedAt,
		module:         module,
		baseGeneration: baseGeneration,
		merged:         merged,
	}
	c.moduleOK = true
}

// goModuleRootStamp stats one repository's go.mod. Missing files get a zero
// stamp, so a later creation or repair changes the stamp and invalidates the
// cached empty identity.
func goModuleRootStamp(root string) goModuleFileStamp {
	stamp := goModuleFileStamp{root: root}
	if info, err := os.Stat(filepath.Join(root, "go.mod")); err == nil {
		stamp.size, stamp.modified = info.Size(), info.ModTime().UnixNano()
	}
	return stamp
}

func goModuleStampRacy(stamp goModuleFileStamp, stampedAt time.Time) bool {
	return stamp.modified != 0 && stamp.modified >= stampedAt.Add(-manifestRacyWindow).UnixNano()
}

func coldMergedGoModules(base map[string]string, prefix, module string) map[string]string {
	merged := make(map[string]string, len(base)+1)
	for k, v := range base {
		merged[k] = v
	}
	merged[prefix] = module
	return merged
}

// lookupModules supplies the Go module identity of an indexing checkout
// before publication without mutating the shared tracked-module snapshot.
// The base map is returned directly once it owns the repository identity;
// otherwise the merged immutable map is cached by base generation and file
// stamp, and cold-file I/O happens outside goModuleMu.
func (c *goModuleColdCache) lookupModules(mi *MultiIndexer, prefix, root string) map[string]string {
	view := mi.goModuleSnapshotView()
	c.reset(prefix, root)
	if prefix == "" || root == "" {
		c.clearModule()
		return view.modules
	}
	if _, owned := view.modules[prefix]; owned {
		c.clearModule()
		return view.modules
	}

	stamp := goModuleRootStamp(root)
	entry := c.module
	if c.moduleOK && entry.stamp == stamp && !goModuleStampRacy(entry.stamp, entry.stampedAt) {
		if entry.module == "" {
			return view.modules
		}
		if entry.baseGeneration == view.generation && entry.merged != nil {
			return entry.merged
		}
		merged := coldMergedGoModules(view.modules, prefix, entry.module)
		c.storeModule(stamp, entry.stampedAt, entry.module, view.generation, merged)
		return merged
	}

	module := readGoModModule(root)
	stampedAt := time.Now()
	if module == "" {
		c.storeModule(stamp, stampedAt, "", view.generation, nil)
		return view.modules
	}
	var merged map[string]string
	if c.moduleOK && entry.module == module && entry.baseGeneration == view.generation && entry.merged != nil {
		merged = entry.merged
	} else {
		merged = coldMergedGoModules(view.modules, prefix, module)
	}
	c.storeModule(stamp, stampedAt, module, view.generation, merged)
	return merged
}

// lookupReplacements supplies replacement rules before publication without
// re-reading every tracked manifest on each lookup. The cache retains one
// replacement generation and cold go.mod stamp for this indexer's current
// root. The shared snapshot owns the repository once it tracks this root, so
// the cold entry is cleared then.
func (c *goModuleColdCache) lookupReplacements(mi *MultiIndexer, prefix, root string) map[string][]resolver.GoModuleReplacement {
	view := mi.goModuleSnapshotView()
	c.reset(prefix, root)
	if prefix == "" || root == "" {
		c.clearReplacement()
		return view.replacements
	}
	if trackedRoot, tracked := view.roots[prefix]; tracked && trackedRoot == root {
		c.clearReplacement()
		return view.replacements
	}

	stamp := goModuleRootStamp(root)
	entry := c.replacement
	if c.replacementOK && entry.stamp == stamp && !goModuleStampRacy(entry.stamp, entry.stampedAt) &&
		entry.replacementGeneration == view.replacementGeneration && entry.merged != nil {
		return entry.merged
	}

	roots := make(map[string]string, len(view.roots)+1)
	for repo, repoRoot := range view.roots {
		roots[repo] = repoRoot
	}
	roots[prefix] = root
	merged := mi.readGoModuleReplacements(roots)
	c.replacement = goModuleColdReplacementEntry{
		stamp:                 stamp,
		stampedAt:             time.Now(),
		replacementGeneration: view.replacementGeneration,
		merged:                merged,
	}
	c.replacementOK = true
	return merged
}
