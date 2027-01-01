package resolver

import (
	"iter"
	"slices"

	"github.com/zzet/gortex/internal/graph"
)

// sqlCallsiteVia marks a cross-language SQL call (mirrors languages.sqlCallsiteVia).
const sqlCallsiteVia = "sql.callsite"

type sqlFunctionKey struct {
	schema string
	name   string
}

// A nil entry means more than one declaration owns this key. Bare RPC
// calls need uniqueness across schemas; SQLx requires the exact schema.
type sqlFunctionIndex map[sqlFunctionKey]*graph.Node

func (idx sqlFunctionIndex) add(n *graph.Node) {
	if n.Name == "" || n.Kind != graph.KindFunction || n.Language != "sql" {
		return
	}
	insert := func(key sqlFunctionKey) {
		if _, exists := idx[key]; exists || n.Meta["sql_overloaded"] == true {
			idx[key] = nil
		} else {
			idx[key] = n
		}
	}
	insert(sqlFunctionKey{name: n.Name})
	if schema, _ := n.Meta["schema"].(string); schema != "" && n.Meta["sql_type"] != "procedure" {
		insert(sqlFunctionKey{schema: schema, name: n.Name})
	}
}

// ResolveSQLCallsites is the framework-dispatch synthesizer that links a
// cross-language SQL function call site (Supabase/PostgREST `.rpc('fn')`,
// SQLAlchemy `func.fn()`, Rust SQLx) to the SQL `CREATE FUNCTION` it invokes.
// The language extractors emit a placeholder EdgeCalls to
// `unresolved::sqlfn::<name>` carrying Meta["via"]="sql.callsite"; this
// pass lands it on the unique SQL KindFunction node of that name.
//
// Full recompute and idempotent: the target is recomputed from the edge's
// sql_function meta, so a reindex of either side re-lands or re-orphans
// the edge. graph.ReindexEdges keeps the adjacency buckets consistent.
// An ambiguous name (two SQL functions) is left on the placeholder.
//
// Returns the number of call edges landed on a SQL function.
func ResolveSQLCallsites(g graph.Store) int {
	if g == nil {
		return 0
	}
	idx := sqlFunctionIndex{}
	for _, n := range nodesByKindsInLanguage(g, "sql", graph.KindFunction) {
		idx.add(n)
	}
	return idx.resolve(g, g.EdgesByKind(graph.EdgeCalls))
}

// A file frontier may contain only one side of the bridge. Look up all
// declarations of the affected names (including overloads in other files),
// and the parked or previously bound callers of edited SQL declarations.
func resolveSQLCallsitesForFiles(g graph.Store, files map[string]*graph.Node, previous []string) int {
	edited := make(map[string]bool)
	for _, name := range previous {
		edited[name] = true
	}
	for _, n := range files {
		if n.Language == "sql" && n.Kind == graph.KindFunction && n.Name != "" {
			edited[n.Name] = true
		}
	}
	var names []string
	for name := range edited {
		names = append(names, name)
	}
	var sites []*graph.Edge
	for e := range g.EdgesByKind(graph.EdgeCalls) {
		if frameworkEdgeVia(e) == sqlCallsiteVia {
			fn, _ := e.Meta["sql_function"].(string)
			sites = append(sites, e)
			names = append(names, fn)
		}
	}
	if len(names) == 0 {
		return 0
	}
	var targets []string
	idx := sqlFunctionIndex{}
	for _, nodes := range g.FindNodesByNames(names) {
		for _, n := range nodes {
			idx.add(n)
			if n.Language != "sql" || n.Kind != graph.KindFunction || !edited[n.Name] {
				continue
			}
			// A bare RPC depends on every schema with this name. A qualified
			// caller can also be parked after an overload was removed.
			bare := graph.SQLFunctionPlaceholder("", n.Name)
			targets = append(targets, n.ID, bare)
			if n.RepoPrefix != "" {
				targets = append(targets, n.RepoPrefix+"::"+bare)
			}
			targets = append(targets, graph.SQLFunctionPlaceholders(n)...)
		}
	}
	if len(targets) > 0 {
		for _, edges := range g.GetInEdgesByNodeIDs(targets) {
			for _, e := range edges {
				if files[e.From] == nil && frameworkEdgeVia(e) == sqlCallsiteVia {
					sites = append(sites, e)
				}
			}
		}
	}
	return idx.resolve(g, slices.Values(sites))
}

func (idx sqlFunctionIndex) resolve(g graph.Store, edges iter.Seq[*graph.Edge]) int {
	resolved := 0
	var reindex []graph.EdgeReindex
	for e := range edges {
		if e == nil || e.Kind != graph.EdgeCalls || e.Meta["via"] != sqlCallsiteVia {
			continue
		}
		fn, _ := e.Meta["sql_function"].(string)
		if fn == "" {
			continue
		}
		schema, _ := e.Meta["sql_schema"].(string)
		target := idx[sqlFunctionKey{schema: schema, name: fn}]
		var want string
		if target != nil {
			want = target.ID
		} else {
			want = graph.SQLFunctionPlaceholder(schema, fn)
			if graph.UnresolvedName(e.To) == graph.UnresolvedName(want) {
				continue // retain the repository prefix on a parked call
			}
		}
		if e.To == want {
			if target != nil {
				resolved++
			}
			continue
		}
		oldTo := e.To
		e.To = want
		if target != nil {
			e.Origin = graph.OriginASTInferred
			e.Confidence = 0.6
			e.ConfidenceLabel = graph.ConfidenceLabelFor(graph.EdgeCalls, 0.6)
			StampSynthesized(e, SynthSQLCallsite)
			resolved++
		} else {
			// Re-orphaned (the SQL function disappeared / became ambiguous).
			e.Origin = graph.OriginASTInferred
			e.Confidence = 0
			e.ConfidenceLabel = ""
			UnstampSynthesized(e)
		}
		reindex = append(reindex, graph.EdgeReindex{Edge: e, OldTo: oldTo})
	}
	if len(reindex) > 0 {
		g.ReindexEdges(reindex)
	}
	return resolved
}
