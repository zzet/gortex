package indexer

import (
	"path/filepath"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/excludes"
)

// watcherExcludeFilter adapts the indexer's exclude matcher to the file
// watcher's PathFilter interface, so events under ignored trees are
// dropped inside the backend rather than crossing the event channel, the
// aggregator and the storm counter first.
//
// It is an optimisation, not a security barrier: handleEvent still runs
// the full isExcluded check, which additionally refuses symlinks that
// escape the repo root. ConfigManager-owned watchers check its cached ignore
// chain here too, at most once per excludePolicyReuse, so a removed ignore
// rule cannot keep hiding future events. Unchanged policy reuses the compiled
// matcher; only a policy change schedules the existing coalesced reconcile.
type watcherExcludeFilter struct{ w *Watcher }

// ShouldInclude reports whether the backend should deliver an event for
// path. A watcher with no matcher includes everything.
func (f *watcherExcludeFilter) ShouldInclude(path string) bool {
	if f == nil || f.w == nil {
		return true
	}
	w := f.w
	path = w.eventPath(path)
	if isProbeMarkerPath(path) {
		return true
	}
	m := w.recentExcludeMatcher()
	root := w.indexer.rootPath
	if root == "" {
		return m == nil || !m.MatchRelEither(path)
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		w.relations.invalidate()
		return true
	}
	ignore := slices.Contains(dirIgnoreFiles, filepath.Base(path))
	include := m == nil || ignore || excludes.IsAgentConfigMCPDir(rel) || excludes.IsAgentConfigMCPFile(rel) || !m.MatchRelEither(rel)
	// Record before aggregation: a second save can move notification of the
	// first behind our barrier. Git's object store, reflogs and fetch metadata cannot hold
	// admitted sources. Windows also echoes the marker's parent directory.
	if rel == ".git" || !include && relationGitNoise(rel) {
		if !include {
			w.relations.filteredGit.Add(1)
		}
	} else if !include || ignore || rel == ".gortex.yaml" || !filepath.IsLocal(rel) {
		w.relations.invalidate()
	} else {
		w.relations.record(rel)
	}
	return include
}

func relationGitNoise(rel string) bool {
	git, sub, ok := strings.Cut(rel, string(filepath.Separator))
	if !ok || git != ".git" {
		return false
	}
	dir, _, _ := strings.Cut(sub, string(filepath.Separator))
	return dir == "objects" || dir == "logs" || sub == "FETCH_HEAD" || sub == "index.lock"
}

// ShouldSkipDir reports whether a manual backend rescan can omit a whole
// directory. Unlike event admission, the walk knows the entry is a directory,
// so directory-only rules must use the matcher's directory form.
func (f *watcherExcludeFilter) ShouldSkipDir(path string) bool {
	if f == nil || f.w == nil {
		return false
	}
	m := f.w.recentExcludeMatcher()
	if m == nil {
		return false
	}
	path = filepath.Clean(f.w.eventPath(path))
	rel := path
	if root := f.w.indexer.rootPath; root != "" {
		var err error
		rel, err = filepath.Rel(root, path)
		if err != nil {
			return false
		}
	}
	// Startup probes live at the watch root or directly inside its .git
	// directory. MCP config folders likewise need their child events.
	if filepath.Base(path) == ".git" || isProbeMarkerPath(path) || excludes.IsAgentConfigMCPDir(rel) {
		return false
	}
	return m.MatchRel(filepath.ToSlash(rel) + "/")
}

// isProbeMarkerPath reports whether path names a watcher handshake probe.
// Single definition so the backend filter and every event-loop consumer
// agree on what a probe looks like.
func isProbeMarkerPath(path string) bool {
	return strings.Contains(filepath.Base(path), probeMarker)
}
