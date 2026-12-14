package mcp

import (
	"context"
	"path/filepath"
	"sort"
	"strings"

	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathkey"
)

// A session whose working directory is a broad root (the home directory, an
// ancestor of it, a filesystem or drive root) is never bound to the
// repositories below it. An editor hands over such a directory when it chose
// no folder, and binding it would scope the session to every repository on
// the machine. That guard stops the implicit binding and any attempt to track
// or index the root. It does not stop a call that names one tracked
// repository below the root: the daemon serves that call as if the session
// had started in the repository. The workspace catalog reads answer without a
// repository and list the ones that can be named.

// broadCWDHint tells an agent in a broad directory how to reach a repository.
const broadCWDHint = "This directory is too broad to bind as the session scope. Name one of these repositories with `repo` " +
	"(its name, or an absolute path inside it) to run a call in it, or start the session in a repository or a workspace folder."

// broadCWDCatalogTools are the catalog reads a broad directory answers
// without naming a repository. They read the tracked-repository registry and
// the checkout catalog, never the graph.
var broadCWDCatalogTools = map[string]bool{
	"capabilities":   true,
	"list_repos":     true,
	"workspace_info": true,
	"list_checkouts": true,
}

// BroadCWDCatalogCall reports whether a tools/call is a catalog read that a
// session in a broad directory may make. Facade spellings are lowered first,
// so workspace(operation:"repos") and list_repos decide the same way.
func (s *Server) BroadCWDCatalogCall(name string, args map[string]any) bool {
	return broadCWDCatalogTools[s.LegacyToolForCall(name, args)]
}

// BroadCWDRepoRoot returns the root of the one tracked repository a tools/call
// names, when that repository lies under the broad directory cwd. The caller
// then serves the call as if the session had started at that root.
//
// The repository is named by `repo` at the top level, under `target`, or in
// one of the facade containers; every selector present must name the same
// repository. A selector is a tracked repository name or an absolute path
// inside one. A relative path, `*` or an unknown name selects nothing, and
// the call keeps the broad-directory refusal. Track and index calls never
// qualify: their subject is a path, and from a broad directory that path is
// the root the guard exists to refuse.
func (s *Server) BroadCWDRepoRoot(cwd, name string, args map[string]any) (string, bool) {
	if s == nil || s.multiIndexer == nil || strings.TrimSpace(cwd) == "" {
		return "", false
	}
	switch s.LegacyToolForCall(name, args) {
	case "track_repository", "index_repository":
		return "", false
	}
	selectors, ok := broadCWDRepoSelectors(args)
	if !ok || len(selectors) == 0 {
		return "", false
	}
	prefix := ""
	for _, selector := range selectors {
		p := s.broadCWDRepoPrefix(selector)
		if p == "" || (prefix != "" && p != prefix) {
			return "", false
		}
		prefix = p
	}
	root, found := s.multiIndexer.RepoRoot(prefix)
	if !found || !pathkey.CanonicalHasPathPrefix(root, cwd) {
		return "", false
	}
	return root, true
}

// broadCWDRepoSelectors collects every repository selector a call carries.
// ok is false when a selector is present but is not a string.
func broadCWDRepoSelectors(args map[string]any) ([]string, bool) {
	var out []string
	add := func(container map[string]any) bool {
		raw, present := container["repo"]
		if !present || raw == nil {
			return true
		}
		value, isString := raw.(string)
		if !isString {
			return false
		}
		out = append(out, value)
		return true
	}
	if !add(args) {
		return nil, false
	}
	for _, key := range append([]string{"target"}, facadeContainerKeys...) {
		if container, isObject := args[key].(map[string]any); isObject && !add(container) {
			return nil, false
		}
	}
	return out, true
}

// broadCWDRepoPrefix resolves one selector to a tracked repository prefix, or
// "" when it names none. A relative path is not resolved: the daemon's own
// working directory is not the caller's, and the caller's is the broad root.
func (s *Server) broadCWDRepoPrefix(selector string) string {
	selector = strings.TrimSpace(selector)
	if selector == "" || selector == "*" {
		return ""
	}
	if meta := s.multiIndexer.GetMetadata(selector); meta != nil {
		return selector
	}
	if !filepath.IsAbs(selector) {
		return ""
	}
	return s.multiIndexer.RepoForFile(filepath.Clean(selector))
}

// BroadCWDRepoNames lists the tracked repositories under cwd, sorted, for the
// broad-directory refusal and instructions.
func (s *Server) BroadCWDRepoNames(cwd string) []string {
	repos := s.trackedReposUnder(cwd)
	names := make([]string, 0, len(repos))
	for name := range repos {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// trackedReposUnder maps each tracked repository rooted under cwd to its root.
func (s *Server) trackedReposUnder(cwd string) map[string]string {
	out := map[string]string{}
	if s == nil || s.multiIndexer == nil || strings.TrimSpace(cwd) == "" {
		return out
	}
	for prefix, meta := range s.multiIndexer.AllMetadata() {
		if meta == nil || meta.RootPath == "" {
			continue
		}
		if pathkey.CanonicalHasPathPrefix(meta.RootPath, cwd) {
			out[prefix] = meta.RootPath
		}
	}
	return out
}

// broadCWDScope is a session directory the broad-root guard refuses to bind.
type broadCWDScope struct {
	cwd    string
	reason string
	repos  map[string]string // repository prefix -> root, under cwd
}

// broadCWDScopeFor reports the request's directory when it is a broad root
// that no tracked repository encloses. A home directory tracked on purpose
// (an operator override) keeps its ordinary scope.
func (s *Server) broadCWDScopeFor(ctx context.Context) (broadCWDScope, bool) {
	if s == nil || s.multiIndexer == nil || s.sessionFor(ctx) == nil {
		return broadCWDScope{}, false
	}
	cwd := strings.TrimSpace(SessionCWDFromContext(ctx))
	if cwd == "" || s.trackedScopeForCWD(cwd).resolved {
		return broadCWDScope{}, false
	}
	reason := indexer.UnsafeIndexRootReason(cwd)
	if reason == "" {
		return broadCWDScope{}, false
	}
	return broadCWDScope{cwd: cwd, reason: reason, repos: s.trackedReposUnder(cwd)}, true
}

func (b broadCWDScope) names() []string {
	names := make([]string, 0, len(b.repos))
	for name := range b.repos {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (b broadCWDScope) members() []map[string]string {
	out := make([]map[string]string, 0, len(b.repos))
	for _, name := range b.names() {
		out = append(out, map[string]string{"name": name, "path": b.repos[name]})
	}
	return out
}

func (b broadCWDScope) repoSet() map[string]bool {
	set := make(map[string]bool, len(b.repos))
	for name := range b.repos {
		set[name] = true
	}
	return set
}
