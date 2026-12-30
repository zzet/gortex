package indexer

import (
	"path/filepath"
	"slices"
	"strconv"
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
	// Startup probes must reach the barrier even under the excluded .git.
	if f == nil || f.w == nil || f.w.isProbeMarkerPath(path) {
		return true
	}
	m := f.w.recentExcludeMatcher()
	if m == nil {
		return true
	}
	path = f.w.eventPath(path)
	root := f.w.indexer.rootPath
	if root == "" {
		return !m.MatchRelEither(path)
	}
	// An ignore file's events keep the per-folder rule cache current, even
	// when the file itself is excluded; the full check still keeps it out
	// of the index.
	if slices.Contains(dirIgnoreFiles, filepath.Base(path)) {
		return true
	}
	rel, err := filepath.Rel(root, path)
	// Defer MCP config paths to the full check, without statting paths in
	// this backend hot path. Other agent-config paths fall to the Builtin
	// exclusion below.
	if err == nil && (excludes.IsAgentConfigMCPDir(rel) || excludes.IsAgentConfigMCPFile(rel)) {
		return true
	}
	// The backend does not know whether this is a file or a folder.
	// A directory-only negation must keep its folder events deliverable.
	if err != nil {
		return true
	}
	return !m.MatchRelEither(rel)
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
	if filepath.Base(path) == ".git" || excludes.IsAgentConfigMCPDir(rel) {
		return false
	}
	return m.MatchRel(filepath.ToSlash(rel) + "/")
}

// Only our own markers directly under a watched root or its .git directory
// are control traffic. The backend can use either spelling of a watched root.
func (w *Watcher) isProbeMarkerPath(path string) bool {
	if !probeBasename(filepath.Base(path)) {
		return false
	}
	dir := filepath.Dir(path)
	if filepath.Base(dir) == ".git" {
		dir = filepath.Dir(dir)
	}
	if roots := w.watchRoots.Load(); roots != nil {
		return slices.ContainsFunc(*roots, func(r watchRoot) bool { return dir == r.reported || dir == r.registered })
	}
	// Start publishes watchRoots before creating any probes. A filter
	// used without starting the watcher has only the index root.
	return dir == w.indexer.rootPath
}

func probeBasename(name string) bool {
	suffix, ok := strings.CutPrefix(name, watcherProbePrefix)
	if !ok {
		return false
	}
	seq := probeSequence(suffix)
	return seq != 0 && seq <= watcherProbeSeq.Load()
}

// probeSequence returns zero unless suffix is a generated sequence-index pair.
func probeSequence(suffix string) uint64 {
	sequence, index, _ := strings.Cut(suffix, "-")
	n, ok := probeNumber(sequence)
	if !ok {
		return 0
	}
	if _, ok := probeNumber(index); !ok {
		return 0
	}
	return n
}

func probeNumber(s string) (uint64, bool) {
	if len(s) > 1 && s[0] == '0' {
		return 0, false
	}
	n, err := strconv.ParseUint(s, 10, 64)
	return n, err == nil
}
