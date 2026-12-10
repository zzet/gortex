package lsp

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf16"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/tsitter"
	"github.com/zzet/gortex/internal/parser/tsitter/cpp"
	"github.com/zzet/gortex/internal/semantic"
)

func (p *Provider) cppOverridesEnabled() bool {
	if p.spec == nil || p.spec.Name != "clangd" || p.noHeavyRequests || !p.languageMatches("cpp") {
		return false
	}
	p.capsMu.RLock()
	implementationDisabled := p.caps.ImplementationProvider == false
	hierarchyDisabled := p.caps.TypeHierarchyProvider == false
	p.capsMu.RUnlock()
	return !implementationDisabled && !hierarchyDisabled && p.Supports("textDocument/implementation")
}

type cppMethodOwner struct {
	namespace string
	name      string
}

func cppOverrideOwner(n *graph.Node, name string) cppMethodOwner {
	namespace, _ := n.Meta["scope_ns"].(string)
	return cppMethodOwner{namespace: namespace, name: name}
}

// nominateStoredCppOverrideBases restores request eligibility for stamped
// types skipped by the live type sweep. An existing compiler-backed type
// edge only nominates a base; it does not authorize any method edge.
func (p *Provider) nominateStoredCppOverrideBases(g graph.Store, view *lspGraphView, repoPrefix string, candidates []*graph.Node, bases map[string]struct{}) map[string]struct{} {
	receivers := make(map[string]struct{})
	for _, node := range candidates {
		if !isCppOverrideMethod(node, repoPrefix) {
			continue
		}
		if receiver, _ := node.Meta["receiver"].(string); receiver != "" {
			receivers[receiver] = struct{}{}
		}
	}
	if len(receivers) == 0 {
		return bases
	}

	var ids []string
	for id, node := range view.nodesByID {
		if !isCppOverrideType(node, repoPrefix) || !nodeAlreadyStamped(node) {
			continue
		}
		_, live := bases[id]
		if _, hasMethod := receivers[node.Name]; hasMethod && !live {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return bases
	}

	provider := p.Name()
	for id, edges := range graph.InEdgesByNodeIDsOfKinds(g, ids, []graph.EdgeKind{graph.EdgeExtends}) {
		for _, edge := range edges {
			if edge.To != id || edge.From == id || edge.Origin != graph.OriginLSPResolved || edge.Confidence != 1 ||
				edge.Meta["semantic_source"] != provider || !isCppOverrideType(view.nodesByID[edge.From], repoPrefix) {
				continue
			}
			if bases == nil {
				bases = make(map[string]struct{})
			}
			bases[id] = struct{}{}
			break
		}
	}
	return bases
}

func isCppOverrideType(n *graph.Node, repoPrefix string) bool {
	return n != nil && n.Kind == graph.KindType && n.Language == "cpp" && n.RepoPrefix == repoPrefix
}

// enrichCppOverrides starts after the type sweep has installed its hops.
// Class ownership selects requests; only clangd's OverriddenBy results can
// authorize an edge. One document is pinned at a time under the sweep budget.
func (p *Provider) enrichCppOverrides(ctx context.Context, g graph.Store, view *lspGraphView, repoPrefix, absRoot string, candidates []*graph.Node, bases map[string]struct{}, session *docSession, result *semantic.EnrichResult, yield *atomic.Int64) {
	baseIDs := make([]string, 0, len(bases))
	for id := range bases {
		baseIDs = append(baseIDs, id)
	}
	owners := make(map[cppMethodOwner]int, len(bases))
	// A previously stamped base can enter via a derived type hop. Restore
	// its namespace from full metadata without widening the light projection.
	for _, base := range g.GetNodesByIDs(baseIDs) {
		if base != nil && base.RepoPrefix == repoPrefix {
			owners[cppOverrideOwner(base, base.Name)]++
		}
	}
	if len(owners) == 0 || ctx.Err() != nil {
		return
	}
	root, err := os.OpenRoot(absRoot)
	if err != nil {
		return
	}
	defer func() { _ = root.Close() }()
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return
	}

	client := p.Client()
	breaker := newPhaseBreaker(lspPhaseFailureStreakLimit(), p.logger, "cpp_overrides", repoPrefix)
	returnedSites := make(map[string]cppDefinitionSites)
	baseSites := make(map[string]cppDefinitionSites)
	for _, method := range candidates {
		if ctx.Err() != nil || breaker.isTripped() {
			break
		}
		if !isCppOverrideMethod(method, repoPrefix) {
			continue
		}
		receiver, _ := method.Meta["receiver"].(string)
		if receiver == "" || owners[cppOverrideOwner(method, receiver)] != 1 {
			continue
		}
		rel := viewPathKey(nodeRelPath(method))
		if !filepath.IsLocal(rel) || !p.servesFile(rel) {
			continue
		}
		path := filepath.Join(absRoot, rel)
		realPath, err := filepath.EvalSymlinks(path)
		if err != nil {
			continue
		}
		physicalRel, err := filepath.Rel(realRoot, realPath)
		if err != nil || !filepath.IsLocal(physicalRel) {
			continue
		}
		content, release, err := session.acquire(client, path)
		if err != nil {
			continue
		}
		sites, seen := baseSites[rel]
		if !seen {
			sites = cppOverrideDefinitionSites(content)
			baseSites[rel] = sites
		}
		site, ok := sites[cppDefinitionFor(method)]
		if !ok || site == (Range{}) || ctx.Err() != nil {
			release()
			continue
		}
		locations, err := p.cppMethodImplementations(ctx, client, path, site.Start)
		release()
		breaker.observe(err == nil)
		if err != nil {
			continue
		}
		var children []*graph.Node
		for _, location := range locations {
			if ctx.Err() != nil {
				break
			}
			child := p.cppOverrideTarget(view, repoPrefix, absRoot, root, location, returnedSites)
			if child != nil && child.ID != method.ID {
				children = append(children, child)
			}
		}
		if len(children) > 0 {
			yield.Add(int64(p.stageCppOverrides(ctx, g, view, method, children, result)))
		}
	}
}

func (p *Provider) cppMethodImplementations(ctx context.Context, client *Client, path string, pos Position) ([]Location, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	timeout := time.Duration(client.callTimeout.Load())
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, context.DeadlineExceeded
		}
		if timeout <= 0 || remaining < timeout {
			timeout = remaining
		}
	}
	p.reqStats.implementations.Add(1)
	var locations []Location
	err := client.call("textDocument/implementation", implementationParams(path, pos), &locations, false, timeout)
	p.reqStats.countAnswer(err)
	return locations, err
}

func isCppOverrideMethod(n *graph.Node, repoPrefix string) bool {
	return n != nil && n.Kind == graph.KindMethod && n.Language == "cpp" && n.RepoPrefix == repoPrefix
}

func (p *Provider) cppOverrideTarget(view *lspGraphView, repoPrefix, absRoot string, root *os.Root, loc Location, cache map[string]cppDefinitionSites) *graph.Node {
	uri, err := url.Parse(loc.URI)
	if err != nil || uri.Scheme != "file" || (uri.Host != "" && uri.Host != "localhost") {
		return nil
	}
	rel := uriToPath(loc.URI, absRoot)
	if rel == "" || !p.servesFile(rel) || loc.Range.Start.Line < 0 || loc.Range.Start.Character < 0 ||
		loc.Range.End.Line != loc.Range.Start.Line || loc.Range.End.Character <= loc.Range.Start.Character {
		return nil
	}
	var matched *graph.Node
	for _, node := range view.nodesByFile[viewPathKey(scopedPath(repoPrefix, rel))] {
		if !isCppOverrideMethod(node, repoPrefix) || loc.Range.Start.Line+1 < node.StartLine || loc.Range.Start.Line+1 > node.EndLine {
			continue
		}
		sites, seen := cache[rel]
		if !seen {
			if content, err := root.ReadFile(filepath.FromSlash(rel)); err == nil {
				sites = cppOverrideDefinitionSites(content)
			}
			cache[rel] = sites
		}
		if sites[cppDefinitionFor(node)] != loc.Range {
			continue
		}
		if matched != nil {
			return nil
		}
		matched = node
	}
	return matched
}

func (p *Provider) stageCppOverrides(ctx context.Context, g graph.Store, view *lspGraphView, base *graph.Node, children []*graph.Node, result *semantic.EnrichResult) int {
	rmu := g.ResolveMutex()
	rmu.Lock()
	defer rmu.Unlock()
	mutations := newLSPMutationBatch()
	before := result.EdgesAdded + result.EdgesConfirmed
	provider := p.Name()
	for _, child := range children {
		existing := view.findMatchingEdge(child.ID, base.ID, graph.EdgeOverrides)
		if existing != nil {
			if graph.OriginRank(existing.Origin) < graph.OriginRank(graph.OriginLSPDispatch) {
				semantic.ConfirmEdge(existing, provider)
				existing.Origin = graph.OriginLSPDispatch
				mutations.stagePersist(existing)
				result.EdgesConfirmed++
			}
			continue
		}
		edge := newLSPResolvedEdge(child.ID, base.ID, graph.EdgeOverrides, child.FilePath, child.StartLine, provider, graph.OriginLSPDispatch)
		if mutations.stageAdd(view, edge) {
			result.EdgesAdded++
		}
	}
	mutations.apply(ctx, g, nil)
	return result.EdgesAdded + result.EdgesConfirmed - before
}

type cppDefinition struct {
	name      string
	startLine int
	endLine   int
}

type cppDefinitionSites map[cppDefinition]Range

func cppDefinitionFor(n *graph.Node) cppDefinition {
	return cppDefinition{name: n.Name, startLine: n.StartLine, endLine: n.EndLine}
}

var cppOverrideDeclarators = sync.OnceValue(func() *parser.PreparedQuery {
	return parser.MustPreparedQuery(`(function_declarator declarator: (_) @name) @declarator`, cpp.GetLanguage())
})

// cppOverrideDefinitionSites maps the line spans retained by the graph to
// exact identifier ranges. A same-line call, declaration without a graph
// definition, or two indistinguishable definition spans cannot bind.
func cppOverrideDefinitionSites(content []byte) cppDefinitionSites {
	tree, err := parser.ParseFile(content, cpp.GetLanguage())
	if err != nil {
		return nil
	}
	defer tree.Close()
	sites := make(cppDefinitionSites)
	root := tree.RootNode()
	root.WithScratch(func() {
		parser.EachMatch(cppOverrideDeclarators(), root, content, func(m parser.QueryResult) {
			decl := m.Captures["declarator"].Node
			def := cppOverrideFunctionDefinition(decl)
			if def == nil {
				return
			}
			name := m.Captures["name"].Node
			for name != nil && (name.Type() == "qualified_identifier" || name.Type() == "template_function" || name.Type() == "template_method") {
				name = name.ChildByFieldName("name")
			}
			if name == nil || name.IsMissing() || name.StartPoint().Row != name.EndPoint().Row {
				return
			}
			switch name.Type() {
			case "identifier", "field_identifier", "destructor_name", "operator_name":
			default:
				return
			}
			key := cppDefinition{name: name.Content(content), startLine: int(def.StartPoint().Row) + 1, endLine: int(def.EndPoint().Row) + 1}
			if _, duplicate := sites[key]; duplicate {
				sites[key] = Range{}
				return
			}
			start, end := name.StartPoint(), name.EndPoint()
			lineStart := name.StartByte() - start.Column
			sites[key] = Range{
				Start: Position{Line: int(start.Row), Character: cppLSPColumn(content[lineStart:name.StartByte()])},
				End:   Position{Line: int(end.Row), Character: cppLSPColumn(content[lineStart:name.EndByte()])},
			}
		})
	})
	return sites
}

func cppOverrideFunctionDefinition(decl *tsitter.Node) *tsitter.Node {
	for parent := decl.Parent(); parent != nil; parent = decl.Parent() {
		switch parent.Type() {
		case "function_definition":
			outer := parent.ChildByFieldName("declarator")
			if outer != nil && outer.Equal(decl) {
				return parent
			}
			return nil
		case "pointer_declarator", "reference_declarator", "parenthesized_declarator":
			decl = parent
		default:
			return nil
		}
	}
	return nil
}

func cppLSPColumn(prefix []byte) int {
	column := 0
	for _, r := range string(prefix) {
		column += utf16.RuneLen(r)
	}
	return column
}
