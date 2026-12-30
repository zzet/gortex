package query

import (
	"sort"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// Name-only call sites.
//
// An extractor emits every call it sees, including the ones it cannot
// bind: `Techs.get_tech(...)` leaves the site parked on the bare-name
// placeholder `unresolved::get_tech`. The resolver then either lands the
// edge on a real symbol or — for a weak-tier guess whose target is not
// import-reachable — reverts it to that same placeholder (see
// resolver.guardCrossPackageCallEdges). Reverting is the right call:
// a guessed binding is worse than none.
//
// But a placeholder is not a node, so those edges are invisible to every
// reverse walk. get_callers on a symbol with 23 call sites and one bound
// edge answers "1 caller", and `min_tier:"text_matched"` cannot widen it
// — there is no text_matched edge to admit, only edges pointing
// somewhere else entirely. The confident wrong answer ("risk: LOW")
// then propagates into impact and rename.
//
// This is the honest floor under that answer. The placeholders a symbol's
// name owns are looked up directly, and the call sites parked on them are
// reported as CANDIDATES: sites that name the symbol and bound to
// nothing. They are counted on every response, so an emptiness is legible
// as "1 verified, 22 unverified" rather than as proof of safety, and the
// rows themselves are returned only under an explicit
// `min_tier:"text_matched"` — they are name-matched evidence and must
// never dilute a default answer.
//
// A value read or written stays open the same way: `c.res` on a receiver of
// unknown type parks a read or a write on `unresolved::*.res`. A question for
// usages counts those places too (NameOnlyOptions.ValueUses); a question for
// callers doesn't.

// NameOnlyCandidateCap bounds how many candidate rows one query
// materialises. A common method name (`Get`, `run`, `handle`) can own
// thousands of unbound sites; the count stays exact past the cap so the
// rollup never under-reports what the row list truncated.
const NameOnlyCandidateCap = 200

// nameOnlyRepoNarrowMax is the most named repositories a scoped name-only
// lookup narrows its placeholder read to. The narrowed read probes the
// repository index for every call site, up to once per repository, and saves
// only the sites outside the scope. A scope spanning many repositories, as a
// reach tool's default scope does in a large workspace, saves the least and
// probes the most, so it reads every site and leaves the scope check to drop
// the rest.
const nameOnlyRepoNarrowMax = 4

// NameOnlyCandidates is the result of a name-only lookup: the total
// number of scoped unbound places naming the symbol, the count of rows
// eligible for explicit expansion after row predicates (Matched), and up to
// NameOnlyCandidateCap projected edges/nodes. Both counts stay exact past the
// row cap.
type NameOnlyCandidates struct {
	Total     int // Scoped candidates before usage-row predicates.
	Matched   int // Eligible expansion rows before the projection cap.
	Truncated bool
	Edges     []*graph.Edge
	Nodes     []*graph.Node

	matchedFilePaths []string
	matchedTestRefs  int
}

// NameOnlyOptions controls a name-only candidate lookup. IncludeRows=false is
// the count-only fast path: it skips sorting, projection, metadata copies and
// node materialization unless scope/test filtering needs source lookups.
// ValueUses also accepts the places that read or write the name, each once:
// a place that is already a usage or an unbound call isn't counted again.
// Match, when set, filters emitted rows by requested usage predicates without
// changing Total (which stays independent of usage row filters).
type NameOnlyOptions struct {
	IncludeRows bool
	ValueUses   bool
	Match       func(e *graph.Edge, from *graph.Node) bool
}

// FindNameOnlyCandidates returns the unbound call sites naming node.
//
// bound is the already-resolved edge set for the same query; a site
// present there is a real, verified reference and is not double-counted
// as a candidate. Candidate edges are COPIES retargeted onto node — the
// graph's own edges still point at their placeholder and are never
// mutated — stamped at the text_matched tier with Meta["name_only"] so
// no consumer can mistake one for a resolved binding.
func (e *Engine) FindNameOnlyCandidates(node *graph.Node, bound []*graph.Edge, opts QueryOptions) NameOnlyCandidates {
	return e.FindNameOnlyCandidatesWithOptions(node, bound, opts, NameOnlyOptions{IncludeRows: true})
}

// FindNameOnlyCandidatesWithOptions is FindNameOnlyCandidates with explicit
// row-materialization and row-predicate controls shared by find_usages and
// get_callers.
func (e *Engine) FindNameOnlyCandidatesWithOptions(node *graph.Node, bound []*graph.Edge, opts QueryOptions, no NameOnlyOptions) NameOnlyCandidates {
	var out NameOnlyCandidates
	if e == nil || node == nil {
		return out
	}
	seen := make(map[callSiteKey]struct{}, len(bound))
	for _, b := range bound {
		if b != nil {
			seen[callSiteKeyOf(b)] = struct{}{}
		}
	}
	needSource := opts.hasScopeFilter() || opts.ExcludeTests || no.IncludeRows
	var candidates []*graph.Edge
	var fromIDs []string
	if needSource {
		fromIDs = make([]string, 0, 32)
	}
	// One batched reverse lookup for all four placeholder shapes — on a
	// disk backend the per-id form would be four query round-trips on the
	// find_usages / get_callers hot path.
	placeholders := graph.UnresolvedNameCandidateIDs(node)
	byPlaceholder := e.placeholderInEdges(placeholders, opts)
	accept := func(edge *graph.Edge, key callSiteKey) {
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		if !needSource {
			out.Total++
			out.Matched++
			return
		}
		candidates = append(candidates, edge)
		fromIDs = append(fromIDs, edge.From)
	}
	for _, placeholder := range placeholders {
		for _, edge := range byPlaceholder[placeholder] {
			if edge != nil && isCallLikeUsageKind(edge.Kind) {
				accept(edge, callSiteKeyOf(edge))
			}
		}
	}
	if no.ValueUses {
		// From here on a place counts once whatever it does with the name, so
		// the kind leaves the key. Writes go first: `x.n += 1` is a write.
		for key := range seen {
			key.kind = ""
			seen[key] = struct{}{}
		}
		// A field or method is used on an object, `x.name`. A bare name is a
		// local variable or a parameter.
		member := node.Kind == graph.KindField || node.Kind == graph.KindMethod
		for _, kind := range []graph.EdgeKind{graph.EdgeWrites, graph.EdgeReads} {
			for _, placeholder := range placeholders {
				if member && !strings.HasPrefix(graph.UnresolvedName(placeholder), "*.") {
					continue
				}
				for _, edge := range byPlaceholder[placeholder] {
					if edge != nil && edge.Kind == kind {
						key := callSiteKeyOf(edge)
						key.kind = ""
						accept(edge, key)
					}
				}
			}
		}
	}
	if !needSource {
		return out
	}
	if len(candidates) == 0 {
		return out
	}
	if no.IncludeRows {
		// Deterministic order — GetInEdges across several placeholders has no
		// inherent ordering, and the cap below must not slice an arbitrary
		// subset differently on each call.
		sort.SliceStable(candidates, func(i, j int) bool {
			if candidates[i].FilePath != candidates[j].FilePath {
				return candidates[i].FilePath < candidates[j].FilePath
			}
			if candidates[i].Line != candidates[j].Line {
				return candidates[i].Line < candidates[j].Line
			}
			return candidates[i].From < candidates[j].From
		})
	}
	fromByID := e.g.GetNodesByIDs(fromIDs)
	var nodes map[string]*graph.Node
	if no.IncludeRows {
		nodes = make(map[string]*graph.Node, len(fromIDs))
		out.matchedFilePaths = make([]string, 0, len(candidates))
	}
	for _, edge := range candidates {
		from := fromByID[edge.From]
		if opts.hasScopeFilter() && (from == nil || !opts.ScopeAllows(from)) {
			continue
		}
		if opts.ExcludeTests && e.isTestSource(from) {
			continue
		}
		out.Total++
		if !no.IncludeRows {
			out.Matched++
			continue
		}
		if no.Match != nil && !no.Match(edge, from) {
			continue
		}
		out.Matched++
		out.matchedFilePaths = append(out.matchedFilePaths, usageEdgeFile(edge, from))
		if e.isTestSource(from) {
			out.matchedTestRefs++
		}
		if len(out.Edges) >= NameOnlyCandidateCap {
			out.Truncated = true
			continue
		}
		out.Edges = append(out.Edges, projectNameOnlyEdge(edge, node.ID))
		if from != nil {
			nodes[from.ID] = from
		}
	}
	if no.IncludeRows {
		for _, n := range nodes {
			out.Nodes = append(out.Nodes, n)
		}
		sort.Slice(out.Nodes, func(i, j int) bool { return out.Nodes[i].ID < out.Nodes[j].ID })
	}
	return out
}

// placeholderInEdges reads the places parked on placeholders. The bare
// placeholders are shared by every repository that uses the name, so a
// query narrowed to a few repositories reads only the places they own when the
// reader can narrow the read. The scope check on each source still applies:
// the narrow drops only sources that check would drop.
func (e *Engine) placeholderInEdges(placeholders []string, opts QueryOptions) map[string][]*graph.Edge {
	if len(opts.RepoAllow) > 0 {
		if scoped, ok := e.g.(graph.RepoScopedInEdgeReader); ok {
			repos := []string{""}
			for repo, allowed := range opts.RepoAllow {
				if allowed && repo != "" {
					repos = append(repos, repo)
				}
			}
			// The empty prefix keeps unowned sources; it is not a named
			// repository and does not count against the limit.
			if len(repos)-1 <= nameOnlyRepoNarrowMax {
				rows, handled, err := scoped.GetInEdgesByNodeIDsFromRepos(placeholders, repos)
				if err == nil && handled {
					return rows
				}
			}
		}
	}
	return e.g.GetInEdgesByNodeIDs(placeholders)
}

// AttachNameOnlyCandidates records the candidate count on sg and, when
// include is true, merges the candidate rows into the result.
//
// The count always rides the response; the rows do not. A name match is
// the weakest evidence the graph has, and silently mixing it into a
// default answer would trade one wrong confident answer for another.
func (sg *SubGraph) AttachNameOnlyCandidates(c NameOnlyCandidates, include bool) {
	if sg == nil || c.Total == 0 {
		return
	}
	sg.NameOnlyCandidates = c.Total
	if !include {
		return
	}
	sg.AddNameOnlyCandidateRows(c)
	extra := c.Matched - len(c.Edges)
	if extra < 0 {
		extra = 0
	}
	sg.TotalNodes = len(sg.Nodes)
	sg.TotalEdges = len(sg.Edges) + extra
}

// AddNameOnlyCandidateRows merges already-projected candidate rows and their
// source nodes into sg without touching totals. Callers refresh totals after
// the full selection/pruning step.
func (sg *SubGraph) AddNameOnlyCandidateRows(c NameOnlyCandidates) {
	if sg == nil || len(c.Edges) == 0 {
		return
	}
	have := make(map[string]struct{}, len(sg.Nodes))
	for _, n := range sg.Nodes {
		if n != nil {
			have[n.ID] = struct{}{}
		}
	}
	for _, n := range c.Nodes {
		if n == nil {
			continue
		}
		if _, dup := have[n.ID]; dup {
			continue
		}
		have[n.ID] = struct{}{}
		sg.Nodes = append(sg.Nodes, n)
	}
	sg.Edges = append(sg.Edges, c.Edges...)
}

func usageEdgeFile(e *graph.Edge, from *graph.Node) string {
	if e != nil && e.FilePath != "" {
		return e.FilePath
	}
	if from != nil && from.FilePath != "" {
		return from.FilePath
	}
	return "(unknown)"
}

// UsageSummaryWithNameOnlyCandidates computes the completeness rollup over
// the selected bound rows plus every eligible matched candidate, including
// candidates omitted by the projection cap. Bound rows are the non-NameOnly
// edges in sg; candidates are accounted from c.Matched and its aggregated
// file/test metadata.
func UsageSummaryWithNameOnlyCandidates(sg *SubGraph, g graph.NodeGetter, c NameOnlyCandidates) *UsageSummary {
	if sg == nil {
		return nil
	}
	nodeByID := make(map[string]*graph.Node, len(sg.Nodes))
	for _, n := range sg.Nodes {
		if n != nil {
			nodeByID[n.ID] = n
		}
	}
	files := make(map[string]struct{}, len(sg.Edges)+len(c.matchedFilePaths))
	refs := 0
	testRefs := 0
	for _, e := range sg.Edges {
		if e == nil || e.NameOnly {
			continue
		}
		refs++
		from := nodeByID[e.From]
		files[usageEdgeFile(e, from)] = struct{}{}
		if graph.NodeIsTest(g, from) {
			testRefs++
		}
	}
	refs += c.Matched
	for _, file := range c.matchedFilePaths {
		files[file] = struct{}{}
	}
	testRefs += c.matchedTestRefs
	if refs == 0 {
		return nil
	}
	return &UsageSummary{NRefs: refs, NFiles: len(files), NTestRefs: testRefs}
}

// projectNameOnlyEdge copies edge with its target rewritten to targetID
// and the weakest tier stamped. The copy is essential: the source edge is
// live graph state whose target must keep pointing at the placeholder so
// a later resolver pass can still bind it.
func projectNameOnlyEdge(edge *graph.Edge, targetID string) *graph.Edge {
	cp := *edge
	cp.To = targetID
	cp.Origin = graph.OriginTextMatched
	cp.Confidence = 0
	cp.ConfidenceLabel = ""
	// Meta is json:"-", so the marker also rides a wire field — otherwise a
	// consumer could not tell this projection from a text_matched edge the
	// resolver actually bound.
	cp.NameOnly = true
	meta := make(map[string]any, len(edge.Meta)+1)
	for k, v := range edge.Meta {
		meta[k] = v
	}
	meta["name_only"] = true
	meta["unresolved_target"] = edge.To
	cp.Meta = meta
	return &cp
}

// callSiteKey identifies one call site so a candidate that the resolver
// also bound (or that two placeholder shapes both yield) is counted once.
type callSiteKey struct {
	from string
	file string
	line int
	kind graph.EdgeKind
}

func callSiteKeyOf(e *graph.Edge) callSiteKey {
	return callSiteKey{from: e.From, file: e.FilePath, line: e.Line, kind: e.Kind}
}

// isCallLikeUsageKind narrows the candidate set to the edge kinds a
// bare-name placeholder can legitimately carry — a call or a
// method-value reference. Import / contract / infrastructure kinds park
// on structured targets, never on a bare name.
func isCallLikeUsageKind(k graph.EdgeKind) bool {
	switch k {
	case graph.EdgeCalls, graph.EdgeReferences:
		return true
	}
	return false
}
