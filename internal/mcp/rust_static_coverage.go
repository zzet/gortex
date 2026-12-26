package mcp

import (
	"context"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// rustCoverageBatchSize bounds every batched adjacency read below: a hub
// candidate with very large fan-in is read in fixed-size chunks (with a
// cancellation check between them), never as one unbounded materialisation.
const rustCoverageBatchSize = 512

// rustFilePath reports the .rs suffix CallAncestorRow carries without a
// node lookup. It only selects which rows are worth hydrating; the node
// read (or the candidate's own Language) is what confirms Rust.
func rustFilePath(path string) bool {
	return strings.HasSuffix(strings.ToLower(path), ".rs")
}

// rustPlausibleNode reports whether a loaded node may be Rust: an explicit
// language, or (for hand-built/legacy rows) an .rs path with none stamped.
func rustPlausibleNode(n *graph.Node) bool {
	if n == nil {
		return false
	}
	return n.Language == "rust" || (n.Language == "" && rustFilePath(n.FilePath))
}

// Static test coverage for Rust differs from file-based languages: Cargo
// runs only functions carrying a harness attribute (#[test], #[sqlx::test],
// #[tokio::test], ...), wherever they live, and never runs a plain helper
// that merely sits in tests/. The indexer's is_test stamp covers both, so
// it cannot by itself prove that a Rust function executed. The helpers
// here are the static-coverage half of that distinction; the attribute
// rule itself is the shared graph.RustHarnessKind.

// rustTestRootMeta reports the entry-point stamp for a Rust test harness
// root. Benchmarks are runnable too, but they are not tests, so they do
// not prove coverage here.
func rustTestRootMeta(n *graph.Node) bool {
	if !rustPlausibleNode(n) {
		return false
	}
	if v, _ := n.Meta["entry_point"].(bool); !v {
		return false
	}
	kind, _ := n.Meta["entry_point_kind"].(string)
	return kind == "rust:test"
}

// rustHasTestAttribute reports whether an outgoing-edge batch carries a
// Rust test harness attribute (#[test], #[sqlx::test], #[rstest], ...).
func rustHasTestAttribute(out []*graph.Edge) bool {
	for _, e := range out {
		if e == nil || e.Kind != graph.EdgeAnnotated {
			continue
		}
		if graph.RustHarnessKind(graph.RustAnnotationName(e.To)) == "rust:test" {
			return true
		}
	}
	return false
}

// rustTestRoots returns the subset of nodes that are runnable Rust test
// roots: stamped entry points, plus functions/methods whose outgoing
// annotation edges carry a test harness attribute. Only plausible Rust
// function/method nodes that lack the stamp are queried, in bounded
// chunks, and only their annotation edges are materialised where the
// reader supports the kind-restricted batch (the wrapper-filtered full
// batch remains the fallback). Callers pass only the bounded set they
// already hold (candidates, or a candidate closure) and check ctx after.
func rustTestRoots(ctx context.Context, reader graph.Reader, nodes []*graph.Node) map[string]bool {
	roots := make(map[string]bool)
	var unstamped []string
	for _, n := range nodes {
		if !rustPlausibleNode(n) {
			continue
		}
		if n.Kind != graph.KindFunction && n.Kind != graph.KindMethod {
			continue
		}
		if rustTestRootMeta(n) {
			roots[n.ID] = true
		} else {
			unstamped = append(unstamped, n.ID)
		}
	}
	if len(unstamped) == 0 || reader == nil {
		return roots
	}
	if ctx == nil {
		ctx = context.Background()
	}
	kindsReader, useKinds := reader.(graph.EdgesByNodeIDsKindsReader)
	for start := 0; start < len(unstamped); start += rustCoverageBatchSize {
		if ctx.Err() != nil {
			return roots
		}
		end := min(start+rustCoverageBatchSize, len(unstamped))
		chunk := unstamped[start:end]
		var rows map[string][]*graph.Edge
		if useKinds {
			rows = kindsReader.GetOutEdgesByNodeIDsKinds(chunk, []graph.EdgeKind{graph.EdgeAnnotated})
		} else {
			rows = reader.GetOutEdgesByNodeIDs(chunk)
		}
		for id, out := range rows {
			if rustHasTestAttribute(out) {
				roots[id] = true
			}
		}
	}
	return roots
}

// rustCoverageCall reports whether e is execution evidence for static
// coverage: a real calls edge, never a reference, a speculative guess, or
// a name-only (zero-confidence text-matched) binding. The provenance rule
// mirrors the change.tests Rust link rule: ast_resolved-or-better always
// qualifies; an ast_inferred call qualifies only with the resolver's own
// proof — a module path in the same repo, an imported/barename-resolved
// cross-repo call, or receiver evidence. Receiver calls
// (`let s = S::new(); s.run()`) bind through the receiver rather than a
// path, and qualify only on typed/selector provenance the resolver or
// extractor actually stamped: a receiver_type, a self/Self rust_recv, a
// typed chain result (receiver_results), a receiver rust_resolution
// reason, or the parser's recorded selector form (recorded_on_object:
// the target was parsed as `*.name`, a call on an object — the shape
// `let s = S::new(); s.run()` keeps when the constructor returns the
// explicit type name and no receiver_type is stamped). Confidence or a
// macro origin alone is not proof: the lone-method lift stamps
// ast_inferred at 0.7 for any unique reachable name, and via_macro
// merely labels a macro-scan recovery, so an inferred edge carrying
// none of the above never qualifies.
func rustCoverageCall(e *graph.Edge) bool {
	if e == nil || e.Kind != graph.EdgeCalls || e.IsSpeculative() {
		return false
	}
	origin := e.EffectiveOrigin()
	if origin != graph.OriginASTInferred {
		return graph.MeetsMinTier(origin, graph.OriginASTResolved)
	}
	p, _ := e.Meta["rust_path"].(string)
	if e.CrossRepo {
		// The Rust cross-repo resolver requires an imported library and a
		// unique public item, including for bare calls through a use binding.
		return p != "" || e.Meta["rust_bare_call"] == true
	}
	if e.Meta["rust_resolution"] == "module_path" && strings.Contains(p, "::") {
		return true
	}
	if rt, _ := e.Meta["receiver_type"].(string); rt != "" {
		return true
	}
	if r, _ := e.Meta["rust_recv"].(string); r == "self" || r == "Self" {
		return true
	}
	if _, ok := e.Meta[graph.MetaReceiverResults]; ok {
		return true
	}
	if graph.RecordedOnObject(e) {
		return true
	}
	switch reason, _ := e.Meta["rust_resolution"].(string); reason {
	case "receiver_type", "receiver_type_alias", "self_receiver", "self_path",
		"field_receiver", "borrowed_trait_field", "generic_trait_bound",
		"self_returning_factory_chain":
		return true
	}
	return false
}
