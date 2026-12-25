package indexer

import (
	"context"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// builderSemanticTarget is the target-side symbol evidence collected while the
// sparse closure already extracts changed files for introduced references.
// Evidence is complete per path: an unsupported, oversized, unreadable, or
// failed extraction deliberately stays incomplete and keeps conservative
// reverse fanout for that path.
type builderSemanticTarget struct {
	files map[string]builderSemanticFile
}

type builderSemanticFile struct {
	shapes   map[string]symbolShape
	results  builderResultTypes
	complete bool
	// wildcardReExport records that the target file re-exports a whole module
	// (`export * from './b'`). See builderWildcardReExportsMoved.
	wildcardReExport bool
}

func newBuilderSemanticTarget(present map[string]struct{}) builderSemanticTarget {
	target := builderSemanticTarget{files: make(map[string]builderSemanticFile, len(present))}
	for rel := range present {
		target.files[rel] = builderSemanticFile{}
	}
	return target
}

func (t *builderSemanticTarget) record(rel string, result *parser.ExtractionResult) {
	if t == nil || result == nil {
		return
	}
	nodes, edges := storedExtractionIdentities(result.Nodes, result.Edges)
	adj := symbolShapeAdjacencyFromExtraction(nodes, edges)
	file := builderSemanticFile{
		shapes:   semanticShapeSet(nodes, adj),
		results:  builderResultTypesOf(nodes, adj),
		complete: true,
	}
	file.wildcardReExport = builderHasWildcardReExport(nodes, edges)
	t.files[rel] = file
}

// builderHasWildcardReExport reports whether a file re-exports a whole module:
// a re-export edge from the file itself that names no single binding.
func builderHasWildcardReExport(nodes []*graph.Node, edges []*graph.Edge) bool {
	files := make(map[string]struct{}, 1)
	for _, node := range nodes {
		if node != nil && node.Kind == graph.KindFile {
			files[node.ID] = struct{}{}
		}
	}
	for _, edge := range edges {
		if edge == nil || edge.Kind != graph.EdgeReExports {
			continue
		}
		if _, fromFile := files[edge.From]; !fromFile {
			continue
		}
		if edge.Meta == nil {
			return true
		}
		if original, _ := edge.Meta["reexport_original"].(string); original != "" {
			continue
		}
		if bindings, _ := edge.Meta["reexport_bindings"].(map[string]any); len(bindings) > 0 {
			if wildcard, _ := edge.Meta["reexport_wildcard"].(bool); !wildcard {
				continue
			}
		}
		return true
	}
	return false
}

// builderWildcardReExportsMoved reports whether a modified file's wildcard
// re-exports may bind its importers differently: it re-exports a whole module
// before or after the change.
//
// A wildcard re-export declares no name in the file, so moving
// `export * from './a'` to `'./b'` adds and reshapes nothing there, and the
// file's importers looked unmoved: they kept their binding to a.ts. Whether
// the wildcards themselves changed cannot be told cheaply: the stored edge is
// resolved and no longer spells './a', and the stored import fingerprint is
// computed over a differently prepared extraction, so it differs from the
// target's even when nothing moved. Every edit to such a file therefore
// re-derives its importers. A file that re-exports whole modules is usually a
// barrel of nothing else, whose edits are re-export changes anyway.
func builderWildcardReExportsMoved(fileNode *graph.Node, baseOut []*graph.Edge, target builderSemanticFile) bool {
	if fileNode == nil {
		return false
	}
	return target.wildcardReExport || builderHasWildcardReExport([]*graph.Node{fileNode}, baseOut)
}

// storedExtractionIdentities is an extraction as a graph store holds it: one
// node per id and one edge per logical edge identity (from, to, kind, file,
// line). The later one is kept, as the in-memory graph does; the SQLite store
// keeps the first edge, so nothing compared may depend on what tells two such
// edges apart. The target-side shapes must be computed from that, because the layer-below shapes they are compared
// with were: an extraction that emits two edges with one identity — the two
// `returns string` edges of `(ref, commit string, err error)`, both on the
// signature's line — or two nodes with one id would otherwise differ from the
// stored shape of an unchanged declaration, and every referrer of it would be
// re-derived as a dependent.
func storedExtractionIdentities(nodes []*graph.Node, edges []*graph.Edge) ([]*graph.Node, []*graph.Edge) {
	nodeAt := make(map[string]int, len(nodes))
	outNodes := make([]*graph.Node, 0, len(nodes))
	for _, node := range nodes {
		if node == nil || node.ID == "" {
			continue
		}
		if i, seen := nodeAt[node.ID]; seen {
			outNodes[i] = node
			continue
		}
		nodeAt[node.ID] = len(outNodes)
		outNodes = append(outNodes, node)
	}
	type edgeIdentity struct {
		from, to string
		kind     graph.EdgeKind
		file     string
		line     int
	}
	edgeAt := make(map[edgeIdentity]int, len(edges))
	outEdges := make([]*graph.Edge, 0, len(edges))
	for _, edge := range edges {
		if edge == nil {
			continue
		}
		key := edgeIdentity{from: edge.From, to: edge.To, kind: edge.Kind, file: edge.FilePath, line: edge.Line}
		if i, seen := edgeAt[key]; seen {
			outEdges[i] = edge
			continue
		}
		edgeAt[key] = len(outEdges)
		outEdges = append(outEdges, edge)
	}
	return outNodes, outEdges
}

// symbolShapeAdjacencyFromExtraction constructs the same bounded shape input
// used by affected-by, directly from one extraction and without a graph write.
func symbolShapeAdjacencyFromExtraction(
	nodes []*graph.Node,
	edges []*graph.Edge,
) symbolShapeAdjacency {
	adj := symbolShapeAdjacency{
		inEdges:  make(map[string][]*graph.Edge),
		outEdges: make(map[string][]*graph.Edge),
		nodes:    make(map[string]*graph.Node, len(nodes)),
	}
	for _, node := range nodes {
		if node != nil && node.ID != "" {
			adj.nodes[node.ID] = node
		}
	}
	for _, edge := range edges {
		if edge == nil {
			continue
		}
		if edge.From != "" {
			adj.outEdges[edge.From] = append(adj.outEdges[edge.From], edge)
		}
		if edge.To != "" {
			adj.inEdges[edge.To] = append(adj.inEdges[edge.To], edge)
		}
	}
	return adj
}

type builderSemanticSeeds struct {
	all     []string
	reverse []string
	// retyped are the declarations of reverse that the change keeps but gives
	// another result type. See builderPathPayload.retyped.
	retyped []string
	// goMod is the edit of the root go.mod, nil when the change set has none
	// or it cannot be compared.
	goMod *goModDelta
}

// builderSemanticSeedNodeIDs returns every seed identity for forward closure
// walking and the conservative subset whose incoming references must be
// re-derived. A complete target extraction may suppress reverse fanout only for
// old referenceable symbols whose stable key, kind, and public shape are
// unchanged. Deleted paths and every incomplete or unshapeable case retain the
// old full-fanout behavior, except the root go.mod, whose nodes are judged by
// the requirements its edit changes (goModDelta).
func builderSemanticSeedNodeIDs(
	ctx context.Context,
	req BuildRequest,
	seeds []string,
	deleted map[string]struct{},
	target builderSemanticTarget,
) (builderSemanticSeeds, error) {
	if err := ctx.Err(); err != nil {
		return builderSemanticSeeds{}, err
	}
	nodesByFile := req.Base.GetFileNodesByPaths(seeds)
	if err := ctx.Err(); err != nil {
		return builderSemanticSeeds{}, err
	}

	byPath := make(map[string][]*graph.Node, len(seeds))
	var allNodes []*graph.Node
	var shapeNodes []*graph.Node
	seen := make(map[string]struct{})
	for _, graphPath := range seeds {
		if err := ctx.Err(); err != nil {
			return builderSemanticSeeds{}, err
		}
		for _, node := range nodesByFile[graphPath] {
			if node == nil || node.ID == "" {
				continue
			}
			if _, duplicate := seen[node.ID]; duplicate {
				continue
			}
			seen[node.ID] = struct{}{}
			byPath[graphPath] = append(byPath[graphPath], node)
			allNodes = append(allNodes, node)
			if node.Name != "" && graph.IsReferenceableSymbol(node.Kind) {
				shapeNodes = append(shapeNodes, node)
			}
		}
	}

	adj, err := builderLoadSymbolShapeAdjacency(ctx, req.Base, shapeNodes, allNodes)
	if err != nil {
		return builderSemanticSeeds{}, err
	}

	goMod, err := readGoModDelta(ctx, req)
	if err != nil {
		return builderSemanticSeeds{}, err
	}

	all := make([]string, 0, len(allNodes))
	reverse := make([]string, 0, len(allNodes))
	var retyped []string
	for _, graphPath := range seeds {
		if err := ctx.Err(); err != nil {
			return builderSemanticSeeds{}, err
		}
		rel, owned := builderRelPath(req.RepoPrefix, graphPath)
		fileEvidence, hasEvidence := target.files[rel]
		_, removed := deleted[rel]
		conservative := !owned || removed || !hasEvidence || !fileEvidence.complete

		changed := make(map[string]struct{})
		importersUnmoved := false
		var results builderResultTypes
		if !conservative {
			before := semanticShapeSet(byPath[graphPath], adj)
			for _, key := range semanticShapeDelta(before, fileEvidence.shapes) {
				changed[key] = struct{}{}
			}
			if len(changed) > 0 {
				results = builderResultTypesOf(byPath[graphPath], adj)
			}
			importersUnmoved = introducesNothingImportable(rel, before, fileEvidence.shapes)
			if importersUnmoved {
				for _, node := range byPath[graphPath] {
					if node.Kind == graph.KindFile &&
						builderWildcardReExportsMoved(node, req.Base.GetOutEdges(node.ID), fileEvidence) {
						importersUnmoved = false
					}
				}
			}
		}
		for _, node := range byPath[graphPath] {
			all = append(all, node.ID)
			if importersUnmoved && node.Kind == graph.KindFile {
				// A file node is bound by path: an import, include or
				// relative reference resolves to it through the file's
				// place in the tree, never its content, and a modified
				// file keeps its place (a deleted one is conservative).
				// What an importer can newly bind through it is a name the
				// change introduces; when there is none an importer can
				// reach, the importers of the package whose anchor file
				// this is are not moved by the edit (a removed or reshaped
				// declaration reaches its referrers through its own node).
				continue
			}
			if goMod.unmoved(req.RepoPrefix, node) {
				continue
			}
			if conservative || node.Name == "" || !graph.IsReferenceableSymbol(node.Kind) {
				reverse = append(reverse, node.ID)
				continue
			}
			if _, shapeChanged := changed[stableSymbolKey(node)]; shapeChanged {
				reverse = append(reverse, node.ID)
				if fileEvidence.results.moved(node.ID, results) {
					retyped = append(retyped, node.ID)
				}
			}
		}
	}
	sort.Strings(all)
	sort.Strings(reverse)
	sort.Strings(retyped)
	return builderSemanticSeeds{all: all, reverse: reverse, retyped: retyped, goMod: goMod}, nil
}

// builderOverloadLine is what the extractors add to the identity of a
// declaration when the file already has one of that identity above it.
var builderOverloadLine = regexp.MustCompile(`_L\d+(C\d+)?$`)

// builderResultType is what one declaration says it returns.
type builderResultType struct {
	// group is the declaration's identity without an overload's line.
	group string
	// named are the bare names its returns edges point at, sorted and once
	// each: two results of one type share an edge.
	named string
	// written is the type as PHP's source has it. An imported alias is resolved
	// in a stored edge and still the alias in a fresh one, so there the text
	// decides. Every other extractor cuts the type arguments off.
	written string
}

func (r builderResultType) same(other builderResultType) bool {
	if r.written != "" && other.written != "" {
		return r.written == other.written
	}
	return r.named == other.named
}

// builderResultTypes are the result types of one file's declarations.
type builderResultTypes struct {
	byID    map[string]builderResultType
	byGroup map[string][]builderResultType
}

func builderResultTypesOf(nodes []*graph.Node, adj symbolShapeAdjacency) builderResultTypes {
	types := builderResultTypes{byID: make(map[string]builderResultType), byGroup: make(map[string][]builderResultType)}
	for _, node := range semanticShapeNodes(nodes) {
		result := builderResultType{group: builderOverloadLine.ReplaceAllString(node.ID, "")}
		if node.Language == "php" {
			result.written, _ = node.Meta["return_type"].(string)
		}
		var names []string
		for _, edge := range adj.outEdges[node.ID] {
			if edge == nil || edge.Kind != graph.EdgeReturns {
				continue
			}
			name := bareTypeName(edge.To)
			// A stored edge to a type parameter names its owner too.
			if _, parameter, found := strings.Cut(name, "#tparam:"); found {
				name = parameter
			}
			names = append(names, builderOverloadLine.ReplaceAllString(name, ""))
		}
		slices.Sort(names)
		result.named = strings.Join(slices.Compact(names), "\x00")
		types.byID[node.ID] = result
		types.byGroup[result.group] = append(types.byGroup[result.group], result)
	}
	return types
}

// returning counts the overloads of a declaration, itself included, that return
// what it does.
func (t builderResultTypes) returning(result builderResultType) int {
	count := 0
	for _, overload := range t.byGroup[result.group] {
		if overload.same(result) {
			count++
		}
	}
	return count
}

// moved reports whether the target, t, still has a declaration of the layer
// below but gives it another result type. An overload can have the identity of
// another one in the target, because it carries a line or is the first in the
// file now. So a different result only counts when fewer overloads than before
// return the old one. A declaration without a result type that gets one counts
// as unmoved: the type analysis binds nothing through a result it can't read,
// and an added annotation normally names the type that was there before.
func (t builderResultTypes) moved(id string, below builderResultTypes) bool {
	before, known := below.byID[id]
	declared := before.named != "" || before.written != ""
	if !known || !declared || len(t.byGroup[before.group]) == 0 {
		return false
	}
	if after, kept := t.byID[id]; kept && after.same(before) {
		return false
	}
	return t.returning(before) < below.returning(before)
}

func builderLoadSymbolShapeAdjacency(
	ctx context.Context,
	base LayerBase,
	symbols, knownNodes []*graph.Node,
) (symbolShapeAdjacency, error) {
	ids := make([]string, 0, len(symbols))
	seen := make(map[string]struct{}, len(symbols))
	for _, node := range symbols {
		if err := ctx.Err(); err != nil {
			return symbolShapeAdjacency{}, err
		}
		if node == nil || node.ID == "" {
			continue
		}
		if _, duplicate := seen[node.ID]; duplicate {
			continue
		}
		seen[node.ID] = struct{}{}
		ids = append(ids, node.ID)
	}
	adj := symbolShapeAdjacency{nodes: make(map[string]*graph.Node, len(knownNodes))}
	if len(ids) > 0 {
		adj.inEdges = base.GetInEdgesByNodeIDs(ids)
		if err := ctx.Err(); err != nil {
			return symbolShapeAdjacency{}, err
		}
		adj.outEdges = base.GetOutEdgesByNodeIDs(ids)
		if err := ctx.Err(); err != nil {
			return symbolShapeAdjacency{}, err
		}
	}
	for _, node := range knownNodes {
		if node != nil && node.ID != "" {
			adj.nodes[node.ID] = node
		}
	}
	missingSet := make(map[string]struct{})
	for _, edges := range adj.inEdges {
		for _, edge := range edges {
			if err := ctx.Err(); err != nil {
				return symbolShapeAdjacency{}, err
			}
			if edge == nil || edge.Kind != graph.EdgeParamOf || edge.From == "" {
				continue
			}
			if _, known := adj.nodes[edge.From]; !known {
				missingSet[edge.From] = struct{}{}
			}
		}
	}
	if len(missingSet) > 0 {
		missing := make([]string, 0, len(missingSet))
		for id := range missingSet {
			missing = append(missing, id)
		}
		sort.Strings(missing)
		for id, node := range base.GetNodesByIDs(missing) {
			adj.nodes[id] = node
		}
		if err := ctx.Err(); err != nil {
			return symbolShapeAdjacency{}, err
		}
	}
	return adj, nil
}

// introducesNothingImportable reports whether a modified file's new shape set
// adds no declaration another package could bind to through an import of it:
// every key it adds is, for a Go file, an unexported name (reachable only from
// inside its own package, whose files do not import it). For any other
// language every added declaration counts, so only a change that adds nothing
// qualifies. An importer that already names what the change adds — a call
// `b.New()` parked on an external-call placeholder until b defines New — is
// re-derived through the file node when this reports false.
func introducesNothingImportable(rel string, before, after map[string]symbolShape) bool {
	goFile := strings.HasSuffix(rel, ".go")
	for key := range after {
		if _, existed := before[key]; existed {
			continue
		}
		if !goFile {
			return false
		}
		name := stableSymbolKeyName(key)
		if i := strings.LastIndexByte(name, '.'); i >= 0 {
			name = name[i+1:]
		}
		if name == "" {
			continue
		}
		if r, _ := utf8.DecodeRuneInString(name); unicode.IsUpper(r) {
			return false
		}
	}
	return true
}
