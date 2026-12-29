package mcp

import (
	"context"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphpath"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/query"
)

// fieldQuery is a search query split into its free-text component and
// any field-qualified clauses (kind: / lang: / path: / repo: /
// project:) lifted out of the raw query string.
type fieldQuery struct {
	Text    string // residual free text after clauses are removed
	Kind    string // kind: clause — comma-separated node kinds
	Flavor  string // flavor: clause — comma-separated structural flavors
	Lang    string // lang: / language: clause — node language
	Path    string // path: clause — file-path substring
	Repo    string // repo: clause — repository prefix
	Project string // project: clause — project slug
	Name    string // name: clause — symbol-name substring post-filter
}

// hasFieldFilters reports whether any post-filter clause (kind / lang
// / path / repo) was supplied. project: is excluded — it merges into
// the query scope rather than acting as a post-filter.
func (fq fieldQuery) hasFieldFilters() bool {
	repo := strings.TrimSpace(fq.Repo)
	return fq.Kind != "" || fq.Flavor != "" || fq.Lang != "" || fq.Path != "" || (repo != "" && repo != "*") || fq.Name != ""
}

// parseFieldQuery splits a raw search string into its free text and
// field-qualified clauses. A whitespace-delimited token of the form
// `field:value` is lifted into a clause when `field` is one of the
// recognised names (kind, lang/language, path, repo, project) and the
// value is non-empty; every other token — including identifiers that
// merely contain a colon, such as `pkg::Type` or a URL — stays in the
// free text verbatim. Field names are case-insensitive; a field that
// appears more than once keeps the last value.
func parseFieldQuery(raw string) fieldQuery {
	var fq fieldQuery
	var text []string
	for _, tok := range strings.Fields(raw) {
		name, value, ok := strings.Cut(tok, ":")
		if !ok || value == "" {
			text = append(text, tok)
			continue
		}
		switch strings.ToLower(name) {
		case "kind":
			fq.Kind = value
		case "flavor":
			fq.Flavor = value
		case "lang", "language":
			fq.Lang = value
		case "path":
			fq.Path = value
		case "repo":
			fq.Repo = value
		case "project":
			fq.Project = value
		case "name":
			fq.Name = value
		default:
			text = append(text, tok)
		}
	}
	fq.Text = strings.Join(text, " ")
	return fq
}

// requestWithInlineScopeClauses returns a request whose repo/project args
// include inline field-query scope clauses when the corresponding explicit
// request arg is absent. The original request is left untouched.
func requestWithInlineScopeClauses(req mcp.CallToolRequest, fq fieldQuery) mcp.CallToolRequest {
	inlineRepo := strings.TrimSpace(fq.Repo)
	inlineProject := strings.TrimSpace(fq.Project)
	if inlineRepo == "" && inlineProject == "" {
		return req
	}

	repoArg := strings.TrimSpace(req.GetString("repo", ""))
	projectArg := strings.TrimSpace(req.GetString("project", ""))
	if (repoArg != "" || inlineRepo == "") && (projectArg != "" || inlineProject == "") {
		return req
	}

	merged := req
	args := make(map[string]any, len(req.GetArguments())+2)
	for k, v := range req.GetArguments() {
		args[k] = v
	}
	if repoArg == "" && inlineRepo != "" {
		args["repo"] = inlineRepo
	}
	if projectArg == "" && inlineProject != "" {
		args["project"] = inlineProject
	}
	merged.Params.Arguments = args
	return merged
}

// normalizeLang folds the common short language aliases (ts, js, py,
// …) onto the canonical language names the indexer stamps on nodes.
// An unrecognised value is returned lowercased and trimmed.
func normalizeLang(l string) string {
	switch v := strings.ToLower(strings.TrimSpace(l)); v {
	case "ts":
		return "typescript"
	case "js":
		return "javascript"
	case "py":
		return "python"
	case "rb":
		return "ruby"
	case "rs":
		return "rust"
	case "kt":
		return "kotlin"
	case "yml":
		return "yaml"
	default:
		return v
	}
}

// applyFieldFilters narrows a node slice by the lang / path / repo
// clauses of a field query. The kind clause is applied separately via
// filterNodesByKind so it can merge with the explicit kind argument.
// Language matching is exact (after alias folding); path matches as a
// case-insensitive substring of the node's file path; repo matches
// the node's repository prefix exactly. Empty clauses are skipped, and
// a node with no repo prefix is never dropped by a repo clause —
// mirroring repoNarrowAdmits. Such a node is owned by no repository (a
// synthetic global external), so a repo clause can only exclude it
// vacuously.
func applyFieldFilters(nodes []*graph.Node, fq fieldQuery) []*graph.Node {
	lang := normalizeLang(fq.Lang)
	path := strings.ToLower(strings.TrimSpace(fq.Path))
	repo := strings.TrimSpace(fq.Repo)
	if repo == "*" {
		repo = ""
	}
	name := strings.ToLower(strings.TrimSpace(fq.Name))
	if lang == "" && path == "" && repo == "" && name == "" {
		return nodes
	}
	out := make([]*graph.Node, 0, len(nodes))
	for _, n := range nodes {
		if lang != "" && strings.ToLower(n.Language) != lang {
			continue
		}
		if path != "" && !strings.Contains(strings.ToLower(n.FilePath), path) {
			continue
		}
		if repo != "" && n.RepoPrefix != "" && n.RepoPrefix != repo {
			continue
		}
		// name: is a case-insensitive substring post-filter on the symbol's
		// own name — narrows "search for X but only nodes whose name contains Y".
		if name != "" && !strings.Contains(strings.ToLower(n.Name), name) {
			continue
		}
		out = append(out, n)
	}
	return out
}

const searchPathDescription = "Comma-separated files, dirs or globs (OR); flat {a,b} groups expand (no brace escapes). *_test.go any depth, dir/* recursive, ** spans directories."

// Reject invalid or oversized patterns before any search lane scans candidates.
// Callers pass already-expanded paths: expansion happens once, at the
// input boundary in resolvePathFilter.
func validateSearchPaths(paths []string) error {
	for _, raw := range paths {
		if !graphpath.IsGlob(raw) {
			continue
		}
		pattern := strings.ReplaceAll(raw, "\\", "/")
		if len(pattern) > graphpath.MaxGlobBytes || strings.Count(pattern, "/")+1 > graphpath.MaxGlobSegments {
			return fmt.Errorf("path glob is too large; limits are %d bytes and %d segments", graphpath.MaxGlobBytes, graphpath.MaxGlobSegments)
		}
		if _, err := path.Match(pattern, ""); err != nil {
			return fmt.Errorf("invalid path glob %q: %w", raw, err)
		}
	}
	return nil
}

// searchPaths keeps repository qualification separate from the glob. A
// wildcard always sees a repository-relative path, never a repository stamp.
type searchPaths struct {
	shared graphpath.Filters
	byRepo map[string]graphpath.Filters
}

func compileSearchPaths(paths, repos []string) searchPaths {
	shared, qualified := splitPathFilterForRepos(normalizePathPrefixes(paths), repos)
	p := searchPaths{shared: graphpath.CompileFilters(shared)}
	if len(qualified) == 0 || (len(shared) != 0 && len(p.shared) == 0) {
		return p
	}
	p.byRepo = make(map[string]graphpath.Filters, len(qualified))
	for repo, filters := range qualified {
		p.byRepo[repo] = graphpath.CompileFilters(filters)
	}
	return p
}

func (p searchPaths) restricted() bool { return len(p.shared) != 0 || len(p.byRepo) != 0 }

func (p searchPaths) match(repo, rel string) bool {
	if len(p.byRepo) == 0 {
		return p.shared.Match(rel)
	}
	own, ok := p.byRepo[repo]
	return (ok && own.Match(rel)) || (len(p.shared) != 0 && p.shared.Match(rel))
}

func (p searchPaths) matchNode(n *graph.Node) bool {
	return p.match(n.RepoPrefix, repoRelativePath(n))
}

func (p searchPaths) apply(scope *query.QueryOptions) {
	if !p.restricted() {
		return
	}
	// Only a repo-independent literal prefix can be pushed into storage.
	if len(p.byRepo) == 0 {
		scope.SearchPathPrefixes = p.shared.Prefixes()
	}
	scope.SearchNodeFilter = p.matchNode
}

func (p searchPaths) filter(nodes []*graph.Node) []*graph.Node {
	if !p.restricted() {
		return nodes
	}
	out := make([]*graph.Node, 0, len(nodes))
	for _, n := range nodes {
		if p.matchNode(n) {
			out = append(out, n)
		}
	}
	return out
}

// scopedRepoPrefixes consumes a private RepoPrefixes snapshot.
func scopedRepoPrefixes(tracked []string, allow map[string]bool) []string {
	if len(tracked) == 0 || len(allow) == 0 {
		return tracked
	}
	return slices.DeleteFunc(tracked, func(rp string) bool { return !allow[rp] })
}

func isRepoQualifiedPrefix(p string, repos []string) bool {
	return slices.ContainsFunc(repos, func(rp string) bool { return rp != "" && (p == rp || strings.HasPrefix(p, rp+"/")) })
}

// repoRelativePath returns a node's file path with its repo prefix
// stripped and back-slashes normalised to forward slashes, so a
// sub-path filter is always expressed relative to the repo root.
func repoRelativePath(n *graph.Node) string {
	p := strings.ReplaceAll(n.FilePath, "\\", "/")
	if n.RepoPrefix != "" {
		p = strings.TrimPrefix(p, n.RepoPrefix+"/")
	}
	return p
}

// normalizePathPrefixes cleans a set of sub-path filters: trims
// whitespace, normalises separators, strips a leading "./" and any
// leading/trailing slashes, and drops empties and duplicates.
func normalizePathPrefixes(paths []string) []string {
	return normalizePathPrefixesWith(paths, func(s string) string { return strings.ReplaceAll(s, "\\", "/") })
}

func normalizePathPrefixesWith(paths []string, slash func(string) string) []string {
	var out []string
	seen := map[string]struct{}{}
	for _, p := range paths {
		p = slash(strings.TrimSpace(p))
		p = strings.TrimPrefix(p, "./")
		p = strings.Trim(p, "/")
		if p == "" {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	return out
}

type pathFilterResult struct {
	paths      []string
	tracked    []string
	pinnedRepo string
	hasForeign bool
	fq         fieldQuery
	// Reject malformed globs and absolute paths in a different checkout.
	err error
}

func narrowRepoAllow(allow map[string]bool, pinnedRepo string) (map[string]bool, bool) {
	if pinnedRepo == "" {
		return allow, false
	}
	if len(allow) == 0 || allow[pinnedRepo] {
		return map[string]bool{pinnedRepo: true}, false
	}
	return nil, true
}

func applyPinnedRepo(resolved *ResolvedScope, pinnedRepo string) bool {
	narrowed, disjoint := narrowRepoAllow(resolved.RepoAllow, pinnedRepo)
	if !disjoint && pinnedRepo != "" {
		resolved.RepoAllow, resolved.Applied = narrowed, "repo:"+pinnedRepo
	}
	return disjoint
}

// relativeToSelectedRoot returns the part of p beneath root, "" for root itself.
// It compares as the lookup that selected root for p did.
func relativeToSelectedRoot(p, root string) string {
	rel, ok := pathkey.RelativeTo(p, root)
	if !ok {
		rel, _ = pathkey.RelativeTo(pathkey.CanonicalPath(p), pathkey.CanonicalPath(root))
	}
	return rel
}

// mapAbsolutePathFilters rewrites, in place, each absolute filter inside a
// tracked root to the repo-prefixed spelling the graph uses, and returns the
// repositories it mapped to. A path in another checkout of a searched repository
// is refused, because the files of the searched checkout would answer for it. A
// path under no known root keeps its spelling: "/pkg/sub" is also a
// repository-relative filter.
func (s *Server) mapAbsolutePathFilters(ctx context.Context, view viewPathRoot, paths []string) ([]string, error) {
	var repos []string
	for i, p := range paths {
		if s.multiIndexer == nil || !filepath.IsAbs(p) {
			continue
		}
		inView := view.contains(p)
		checkout, found, err := s.checkoutForAbsoluteFilter(ctx, p, inView)
		if err != nil {
			// A catalog fault must not fail the search. It loses only the
			// checkout match: the repository mapping and the refusals below
			// need no catalog.
			if s.logger != nil {
				s.logger.Debug("mcp: absolute path filter checkout lookup", zap.String("path", p), zap.Error(err))
			}
			checkout, found = store_sqlite.Checkout{}, false
		}
		// Only a checkout nested in the view owns a path that the view contains.
		if inView && (!found || pathkey.EqualPaths(checkout.RootPath, view.root) || !view.contains(checkout.RootPath)) {
			continue
		}
		if found && pathkey.EqualPaths(checkout.RootPath, view.root) {
			paths[i] = filepath.Join(view.root, relativeToSelectedRoot(p, view.root))
			continue
		}
		if found && checkout.EffectiveMode == store_sqlite.CheckoutModeAutomatic && s.checkoutInSessionScope(ctx, checkout) == nil {
			return nil, graphview.NewViewError(graphview.CodeSelectorConflict, fmt.Sprintf(
				"path %q is in a linked worktree this request does not search; select it with view:{kind:\"worktree\",path:%q}", p, checkout.RootPath))
		}
		repo := s.multiIndexer.RepoForFile(p)
		if repo == "" {
			continue
		}
		root, _ := s.multiIndexer.RepoRoot(repo)
		if repo == view.repoPrefix {
			return nil, graphview.NewViewError(graphview.CodeSelectorConflict, fmt.Sprintf(
				"path %q is in the checkout at %q, which this request does not search; select it with view:{kind:\"base\",graph_id:%q}", p, root, indexer.GraphIDFor(repo)))
		}
		paths[i] = joinRepoPrefix(repo, filepath.ToSlash(relativeToSelectedRoot(p, root)))
		repos = append(repos, repo)
	}
	return repos, nil
}

func (s *Server) resolvePathFilter(ctx context.Context, req mcp.CallToolRequest, fq fieldQuery) pathFilterResult {
	// Expand once here, before absolute mapping/view classification:
	// each expanded spelling keeps the boundary/wildcard/literal rules
	// it would have had written out. Malformed groups refuse the filter.
	rawPaths, err := graphpath.ExpandCSV(req.GetString("path", ""))
	if err != nil {
		return pathFilterResult{fq: fq, err: err}
	}
	fqIdx := -1
	if p := strings.TrimSpace(fq.Path); p != "" {
		// Inline path: is one literal token — expand its groups, but a
		// plain comma in it is not a list separator.
		pieces, err := graphpath.ExpandBraces(p)
		if err != nil {
			return pathFilterResult{fq: fq, err: err}
		}
		// The path filter handles globs, brace alternatives and comma
		// lists; don't also require their literal spelling as a
		// substring in applyFieldFilters. A single plain literal piece
		// keeps the substring clause (and its relaxation semantics).
		if len(pieces) == 1 && !graphpath.IsGlob(pieces[0]) {
			fqIdx = len(rawPaths)
		} else {
			fq.Path = ""
		}
		rawPaths = append(rawPaths, pieces...)
	}
	if scopeArg := strings.TrimSpace(req.GetString("scope", "")); scopeArg != "" {
		if sc, ok := s.lookupScope(scopeArg); ok {
			pieces, err := graphpath.ExpandPaths(sc.Paths)
			if err != nil {
				if errors.Is(err, graphpath.ErrTooManyPaths) {
					return pathFilterResult{fq: fq, err: fmt.Errorf("scope %q: %w; save it again with fewer paths", scopeArg, err)}
				}
				return pathFilterResult{fq: fq, err: fmt.Errorf("scope %q: %w", scopeArg, err)}
			}
			rawPaths = append(rawPaths, pieces...)
		}
	}
	// Each source is individually bounded above (256/64/256); this one
	// check binds their union to the same total before any matching.
	if len(rawPaths) > graphpath.MaxExpandedPaths {
		return pathFilterResult{fq: fq, err: fmt.Errorf("%w: exceeds %d across path, inline path: and scope combined", graphpath.ErrTooManyPaths, graphpath.MaxExpandedPaths)}
	}
	view := requestViewPathRoot(ctx)
	absRepos, err := s.mapAbsolutePathFilters(ctx, view, rawPaths)
	if err != nil {
		return pathFilterResult{fq: fq, err: err}
	}
	if err := validateSearchPaths(rawPaths); err != nil {
		return pathFilterResult{fq: fq, err: err}
	}
	if fqIdx >= 0 {
		fq.Path = rawPaths[fqIdx]
	}
	if view.root == "" || requestReadsCommittedTree(ctx) {
		pf := pathFilterResult{paths: rawPaths, fq: fq}
		if len(absRepos) > 0 {
			home, _ := s.sessionLocality(ctx)
			pf.tracked = s.repoPrefixesSnapshot()
			pf.hasForeign = slices.ContainsFunc(absRepos, func(repo string) bool { return repo != home })
		}
		return pf
	}
	if fq.Repo != "" && fq.Repo != "*" {
		if p := s.resolveRepoPrefixForRequest(ctx, fq.Repo); p != "" {
			fq.Repo = p
		}
	}
	if len(rawPaths) == 0 {
		return pathFilterResult{fq: fq}
	}
	prefixes, cwd, primaryRoot := s.repoPrefixesSnapshot(), SessionCWDFromContext(ctx), s.primaryRootForView(view)
	actives := make([]bool, len(rawPaths))
	allActive, anyWhole, hasForeign := true, false, false
	for i, p := range rawPaths {
		v, active, whole, foreign := "", false, false, false
		switch c := classifyViewPath(prefixes, view, cwd, primaryRoot, p, true, true); c.kind {
		case viewPathWorktreeRelative, viewPathTrackedOwn:
			v, active, whole = c.rel, true, c.rel == ""
		case viewPathTrackedForeign:
			v, foreign = joinRepoPrefix(c.repoPrefix, c.rel), true
		case viewPathEscaped:
			v, foreign = p, true
		default:
			v, whole = c.rel, c.rel == ""
		}
		rawPaths[i], actives[i] = v, active
		allActive, anyWhole, hasForeign = allActive && active, anyWhole || whole, hasForeign || foreign
		if i == fqIdx {
			if active && whole {
				fq.Path = ""
			} else if active {
				fq.Path = joinRepoPrefix(view.repoPrefix, v)
			} else if v != "" {
				fq.Path = strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(v), "\\", "/"), "./")
			}
		}
	}
	if anyWhole && (allActive || (view.repoPrefix == "" && !hasForeign)) {
		return pathFilterResult{pinnedRepo: view.repoPrefix, fq: fq}
	}
	out := rawPaths[:0]
	for i, v := range rawPaths {
		// Preserve the distinction between an alias root and a literal
		// directory with a tracked repository's name (wt/repo -> repo/repo).
		if actives[i] && view.repoPrefix != "" && (!allActive || isRepoQualifiedPrefix(v, prefixes)) {
			v = joinRepoPrefix(view.repoPrefix, v)
		}
		if v != "" {
			out = append(out, v)
		}
	}
	pinned := ""
	if allActive {
		pinned = view.repoPrefix
	}
	return pathFilterResult{paths: out, tracked: prefixes, pinnedRepo: pinned, hasForeign: hasForeign, fq: fq}
}

// knownFlavorValues is the closed structural-flavor vocabulary that
// producers stamp onto Meta["type_flavor"] (plus the cross-key
// "component" bridge). It is what the codegraph-compat shim consults
// to tell a flavor value apart from a real node kind.
var knownFlavorValues = map[string]struct{}{
	"class": {}, "struct": {}, "enum": {}, "interface": {}, "trait": {},
	"protocol": {}, "object": {}, "record": {}, "type_alias": {}, "newtype": {},
	"anonymous_class": {}, "component": {}, "message": {}, "service": {},
	"table": {}, "view": {}, "module": {}, "signature": {}, "type_def": {},
	"instance": {}, "hook": {}, "play": {}, "typedef": {},
}

// isKnownFlavor reports whether v (case-insensitive) is in the closed
// flavor vocabulary.
func isKnownFlavor(v string) bool {
	_, ok := knownFlavorValues[strings.ToLower(strings.TrimSpace(v))]
	return ok
}

// splitFlavors splits a comma-separated flavor argument into its
// non-empty, trimmed values (the OR set).
func splitFlavors(arg string) []string {
	var out []string
	for _, f := range strings.Split(arg, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

// nodeMatchesFlavor reports whether a node matches any of the given
// flavor values (case-insensitive on both sides). The value
// "component" is a special bridging sentinel: it matches any node
// carrying a non-empty Meta["ui_component"] OR a
// Meta["type_flavor"]=="component" — so a React function component
// (KindFunction, ui_component=react, no type_flavor) and a Svelte SFC
// type (type_flavor=component) both match. Every other value is an
// exact, case-insensitive match against Meta["type_flavor"].
func nodeMatchesFlavor(n *graph.Node, flavors []string) bool {
	if n == nil || n.Meta == nil {
		return false
	}
	tf, _ := n.Meta["type_flavor"].(string)
	uc, _ := n.Meta["ui_component"].(string)
	return flavorMatchesResolved(tf, uc, flavors)
}

// flavorMatchesResolved is the matcher core shared by nodeMatchesFlavor
// (type_flavor + ui_component read off one node) and the find_usages
// owner-resolution path (type flavor read off the FROM node's enclosing
// owner type, ui_component off the FROM node itself). Both values are
// matched case-insensitively; "component" is the cross-key bridge.
func flavorMatchesResolved(typeFlavor, uiComponent string, flavors []string) bool {
	tf := strings.ToLower(typeFlavor)
	for _, f := range flavors {
		f = strings.ToLower(strings.TrimSpace(f))
		if f == "" {
			continue
		}
		if f == "component" {
			if uiComponent != "" || tf == "component" {
				return true
			}
			continue
		}
		if tf == f {
			return true
		}
	}
	return false
}

// applyFlavorFilter narrows a node slice to those whose structural
// flavor matches the comma-separated flavor argument (union / OR). An
// empty argument is a no-op.
func applyFlavorFilter(nodes []*graph.Node, flavorArg string) []*graph.Node {
	flavors := splitFlavors(flavorArg)
	if len(flavors) == 0 {
		return nodes
	}
	out := make([]*graph.Node, 0, len(nodes))
	for _, n := range nodes {
		if nodeMatchesFlavor(n, flavors) {
			out = append(out, n)
		}
	}
	return out
}

// reclassifyKindFlavor is the codegraph-compatibility shim. codegraph
// exposes structural kinds as kind:class|struct|enum|component, but
// those are flavor values, not gortex node kinds — a bare
// filterNodesByKind on them returns empty. This splits a
// comma-separated kind argument into the values that are real node
// kinds (returned as kinds) and the values that are flavor-only
// (returned as flavors), so the caller can route each to the right
// filter. A value that is both a kind and a flavor (interface, table,
// module) keeps its node-kind meaning. Returns the original kindArg
// and an empty flavors when nothing reclassifies.
func reclassifyKindFlavor(kindArg string) (kinds string, flavors string) {
	var ks, fs []string
	for _, v := range strings.Split(kindArg, ",") {
		t := strings.TrimSpace(v)
		if t == "" {
			continue
		}
		if !graph.IsValidNodeKind(strings.ToLower(t)) && isKnownFlavor(t) {
			fs = append(fs, t)
		} else {
			ks = append(ks, t)
		}
	}
	return strings.Join(ks, ","), strings.Join(fs, ",")
}
