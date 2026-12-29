package mcp

import (
	"context"
	"iter"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphpath"
	"github.com/zzet/gortex/internal/testpath"
)

func untestedCandidates(ctx context.Context, reader graph.Reader, scope graph.NodeScope, filePrefix string) ([]*graph.Node, error) {
	var out []*graph.Node
	for _, kind := range []graph.NodeKind{graph.KindFunction, graph.KindMethod} {
		var rows iter.Seq[*graph.Node]
		if scoped, ok := reader.(graph.NodeScopedDeadCodeReader); ok {
			rows = scoped.NodesByKindInScope(kind, nil, scope)
		} else {
			rows = reader.NodesByKind(kind)
		}
		for node := range rows {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			// External and stub symbols are not first-party code, so no test
			// of this workspace can cover them; dead_code drops them too.
			if node == nil || graph.IsExternalOrStub(node) {
				continue
			}
			if scope.Allows(node) && !graph.NodeIsTest(reader, node) && graphpath.HasPrefix(node.FilePath, filePrefix) {
				out = append(out, node)
			}
		}
	}
	// A Rust harness root can live in a production path without an is_test
	// stamp (an older index, or an attribute the entry-point pass does not
	// stamp). It is test code, not an untested candidate. Helpers in tests/
	// stay excluded by NodeIsTest above; this only drops proven roots, in
	// one batched annotation lookup over the Rust candidates.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	roots := rustTestRoots(ctx, reader, out)
	if len(roots) > 0 {
		kept := out[:0]
		for _, node := range out {
			if !roots[node.ID] {
				kept = append(kept, node)
			}
		}
		out = kept
	}
	return out, ctx.Err()
}

// candidateTestCoverage walks callers of the candidate identities, retaining
// every reader-visible calls/references edge in that ancestor closure. Tests
// outside the candidate scope remain evidence: a real foreign caller is not an
// unrelated repository. Every test-to-candidate path lies in this closure, so
// a final forward walk over it agrees with seeding every test in the corpus
// without enumerating tests or edges disconnected from the candidates.
//
// Rust is the exception to the legacy path/stamp seeding: Cargo runs only
// harness-attribute functions, and only qualifying calls edges execute a
// callee (see rustCoverageCall). An edge touching a Rust node therefore
// propagates coverage only when a batched edge read proves it a qualifying
// call, and a Rust source seeds the walk only when rustTestRoots proves it
// a runnable test — an uncalled tests/ fixture, however well stamped,
// seeds nothing. Edges with no Rust endpoint keep the legacy rule exactly,
// so other languages (and missing intermediate identities) are unchanged.
func candidateTestCoverage(ctx context.Context, reader graph.Reader, candidates []*graph.Node) (covered map[string]bool, fanIn map[string]int, err error) {
	ids := make([]string, 0, len(candidates))
	candidateIDs := make(map[string]bool, len(candidates))
	nodesByID := make(map[string]*graph.Node, len(candidates))
	for _, node := range candidates {
		if node == nil {
			continue
		}
		nodesByID[node.ID] = node
		if !candidateIDs[node.ID] {
			candidateIDs[node.ID] = true
			ids = append(ids, node.ID)
		}
	}
	rows, err := graph.CallAncestorsContext(ctx, reader, ids)
	if err != nil {
		return nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	type sourceInfo struct {
		kind graph.NodeKind
		file string
	}
	sources := make(map[string]sourceInfo, len(rows))
	for _, row := range rows {
		if _, ok := sources[row.From]; !ok {
			sources[row.From] = sourceInfo{kind: row.FromKind, file: row.FromFile}
		}
	}
	// Hydrate only the sources that can change classification, in the one
	// batch the legacy stamp check always paid: non-test-file functions
	// (their is_test stamp is the seed evidence), plus test-file
	// functions in .rs files (Cargo may or may not run them, so Rust
	// needs the node). Every other endpoint is already known without a
	// lookup: candidates carry their node, and any other intermediate a
	// walk can continue through appears above as a source. A closure
	// with no .rs rows and no Rust candidates therefore does no work
	// beyond the legacy stamp batch, and never enumerates tests or
	// edges disconnected from the candidates.
	var lookup []string
	for id, src := range sources {
		if candidateIDs[id] || (src.kind != graph.KindFunction && src.kind != graph.KindMethod) {
			continue
		}
		if !testpath.IsTestFile(src.file) || rustFilePath(src.file) {
			lookup = append(lookup, id)
		}
	}
	if len(lookup) > 0 {
		for id, node := range reader.GetNodesByIDs(lookup) {
			if node != nil {
				nodesByID[id] = node
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
	}
	languageOf := func(id string) string {
		if n := nodesByID[id]; n != nil {
			if n.Language != "" {
				return n.Language
			}
			if rustFilePath(n.FilePath) {
				return "rust"
			}
		}
		return ""
	}
	rustEdge := func(row graph.CallAncestorRow) bool {
		return languageOf(row.From) == "rust" || languageOf(row.To) == "rust"
	}
	// Prove the Rust-touching edges. Only pairs present in the closure
	// are retained, and targets are read in bounded chunks, so a hub
	// candidate's fan-in cannot materialise its whole incoming adjacency
	// (or a qualifying map larger than the closure) in one read.
	qualifying := make(map[[2]string]bool)
	wanted := make(map[[2]string]bool)
	var rustTargets []string
	seenTarget := make(map[string]bool)
	for _, row := range rows {
		if rustEdge(row) {
			wanted[[2]string{row.From, row.To}] = true
			if !seenTarget[row.To] {
				seenTarget[row.To] = true
				rustTargets = append(rustTargets, row.To)
			}
		}
	}
	for start := 0; start < len(rustTargets); start += rustCoverageBatchSize {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		end := min(start+rustCoverageBatchSize, len(rustTargets))
		chunk := rustTargets[start:end]
		var incoming map[string][]*graph.Edge
		if store, ok := reader.(graph.Store); ok {
			// Kind-restricted batch where the backend supports it: only
			// calls edges can qualify, so nothing else materialises.
			incoming = graph.InEdgesByNodeIDsOfKinds(store, chunk, []graph.EdgeKind{graph.EdgeCalls})
		} else {
			incoming = reader.GetInEdgesByNodeIDs(chunk)
		}
		for _, edges := range incoming {
			for _, e := range edges {
				pair := [2]string{e.From, e.To}
				if wanted[pair] && rustCoverageCall(e) {
					qualifying[pair] = true
				}
			}
		}
	}
	if len(rustTargets) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
	}
	fanIn = make(map[string]int, len(candidates))
	forward := make(map[string][]string)
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if rustEdge(row) && !qualifying[[2]string{row.From, row.To}] {
			continue
		}
		if candidateIDs[row.To] {
			fanIn[row.To]++
		}
		forward[row.From] = append(forward[row.From], row.To)
	}
	// Seed classification. Rust sources need harness proof (one batched
	// annotation lookup over the closure's Rust functions); every other
	// source keeps the legacy rule — the indexer stamps every function in
	// a test path is_test, graph.NodeIsTest falls back to the same path
	// predicate, and an annotation-discovered test in a production path
	// (Rust #[test] before its language was classified, JVM @Test) is
	// found by that stamp. Candidates were already classified by it.
	var rustSources []*graph.Node
	for id, src := range sources {
		if candidateIDs[id] || (src.kind != graph.KindFunction && src.kind != graph.KindMethod) {
			continue
		}
		if languageOf(id) == "rust" {
			if n := nodesByID[id]; n != nil {
				rustSources = append(rustSources, n)
			}
		}
	}
	rustRoots := rustTestRoots(ctx, reader, rustSources)
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	var tests []string
	for id, src := range sources {
		if candidateIDs[id] || (src.kind != graph.KindFunction && src.kind != graph.KindMethod) {
			continue
		}
		if languageOf(id) == "rust" {
			if rustRoots[id] {
				tests = append(tests, id)
			}
			continue
		}
		if testpath.IsTestFile(src.file) {
			tests = append(tests, id)
		} else if n := nodesByID[id]; n != nil && graph.NodeIsTest(reader, n) {
			tests = append(tests, id)
		}
	}
	covered = make(map[string]bool, len(tests))
	for _, id := range tests {
		covered[id] = true
	}
	for len(tests) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		var next []string
		for _, id := range tests {
			for _, target := range forward[id] {
				if !covered[target] {
					covered[target] = true
					next = append(next, target)
				}
			}
		}
		tests = next
	}
	return covered, fanIn, ctx.Err()
}
