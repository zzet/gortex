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

// goModuleColdKey identifies a cold repository's lookup cache entry by both
// prefix and root: a re-track or path move must not reuse another root's
// manifest identity.
type goModuleColdKey struct {
	prefix string
	root   string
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

// coldGoModules supplies the Go module identity of an indexing checkout
// before publication without mutating the shared tracked-module snapshot.
// The base map is returned directly once it owns the repository identity;
// otherwise the merged immutable map is cached by base generation and file
// stamp, and cold-file I/O happens outside goModuleMu.
func (mi *MultiIndexer) coldGoModules(prefix, root string) map[string]string {
	view := mi.goModuleSnapshotView()
	if prefix == "" || root == "" {
		return view.modules
	}
	if _, known := view.modules[prefix]; known {
		return view.modules
	}
	key := goModuleColdKey{prefix: prefix, root: root}
	mi.goModuleMu.Lock()
	entry, ok := mi.goModuleColdModules[key]
	mi.goModuleMu.Unlock()

	stamp := goModuleRootStamp(root)
	if ok && entry.stamp == stamp && !goModuleStampRacy(entry.stamp, entry.stampedAt) {
		if entry.module == "" {
			return view.modules
		}
		if entry.baseGeneration == view.generation && entry.merged != nil {
			return entry.merged
		}
		merged := coldMergedGoModules(view.modules, prefix, entry.module)
		mi.storeColdModule(key, entry.stamp, entry.stampedAt, entry.module, view.generation, merged)
		return merged
	}

	module := readGoModModule(root)
	stampedAt := time.Now()
	if module == "" {
		mi.storeColdModule(key, stamp, stampedAt, "", view.generation, nil)
		return view.modules
	}
	var merged map[string]string
	if ok && entry.module == module && entry.baseGeneration == view.generation && entry.merged != nil {
		merged = entry.merged
	} else {
		merged = coldMergedGoModules(view.modules, prefix, module)
	}
	mi.storeColdModule(key, stamp, stampedAt, module, view.generation, merged)
	return merged
}

func (mi *MultiIndexer) storeColdModule(key goModuleColdKey, stamp goModuleFileStamp, stampedAt time.Time, module string, baseGeneration uint64, merged map[string]string) {
	mi.goModuleMu.Lock()
	defer mi.goModuleMu.Unlock()
	if mi.goModuleColdModules == nil {
		mi.goModuleColdModules = make(map[goModuleColdKey]goModuleColdModuleEntry)
	}
	mi.goModuleColdModules[key] = goModuleColdModuleEntry{
		stamp:          stamp,
		stampedAt:      stampedAt,
		module:         module,
		baseGeneration: baseGeneration,
		merged:         merged,
	}
}

// coldGoModuleReplacements supplies replacement rules before publication
// without re-reading every tracked manifest on each lookup. The cache key
// includes the replacement generation (which advances when tracked provider
// roots or replacement rules change) plus the cold go.mod stamp.
func (mi *MultiIndexer) coldGoModuleReplacements(prefix, root string) map[string][]resolver.GoModuleReplacement {
	view := mi.goModuleSnapshotView()
	if prefix == "" || root == "" {
		return view.replacements
	}
	if trackedRoot, ok := view.roots[prefix]; ok && trackedRoot == root {
		return view.replacements
	}
	key := goModuleColdKey{prefix: prefix, root: root}
	mi.goModuleMu.Lock()
	entry, ok := mi.goModuleColdReplacements[key]
	mi.goModuleMu.Unlock()

	stamp := goModuleRootStamp(root)
	if ok && entry.stamp == stamp && !goModuleStampRacy(entry.stamp, entry.stampedAt) &&
		entry.replacementGeneration == view.replacementGeneration && entry.merged != nil {
		return entry.merged
	}

	roots := make(map[string]string, len(view.roots)+1)
	for repo, repoRoot := range view.roots {
		roots[repo] = repoRoot
	}
	roots[prefix] = root
	merged := mi.readGoModuleReplacements(roots)

	mi.goModuleMu.Lock()
	if mi.goModuleColdReplacements == nil {
		mi.goModuleColdReplacements = make(map[goModuleColdKey]goModuleColdReplacementEntry)
	}
	mi.goModuleColdReplacements[key] = goModuleColdReplacementEntry{
		stamp:                 stamp,
		stampedAt:             time.Now(),
		replacementGeneration: view.replacementGeneration,
		merged:                merged,
	}
	mi.goModuleMu.Unlock()
	return merged
}
