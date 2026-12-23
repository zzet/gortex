package resolver

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

const pythonInitMaxHierarchyDepth = 16

// ResolvePythonInitCalls counts a resolved call to a Python class (`V2()`,
// `mod.V1()`) as a call to its `__init__` method when the class defines or
// inherits one. The original edge to the class node stays intact so class
// usages and type navigation keep working, while coverage, get_callers, and
// impact also see callers reaching `__init__`.
func ResolvePythonInitCalls(g graph.Store) int {
	if g == nil {
		return 0
	}

	existing := map[graph.EdgeIdentity]bool{}
	var candidateCalls []*graph.Edge
	synthesized := 0
	for e := range g.EdgesByKind(graph.EdgeCalls) {
		if e == nil {
			continue
		}
		if IsSynthesizedBy(e, SynthPythonInit) {
			existing[graph.EdgeIdentityFor(e)] = true
			synthesized++
			continue
		}
		if graph.IsUnresolvedTarget(e.To) {
			continue
		}
		if strings.HasSuffix(e.To, ".__init__") {
			existing[graph.EdgeIdentityFor(e)] = true
		}
		if e.FilePath != "" && !isPythonSourcePath(e.FilePath) {
			continue
		}
		candidateCalls = append(candidateCalls, e)
	}
	if len(candidateCalls) == 0 {
		return synthesized
	}

	uniqueTargetIDs := make([]string, 0, len(candidateCalls))
	seenTarget := make(map[string]struct{}, len(candidateCalls))
	for _, e := range candidateCalls {
		if _, ok := seenTarget[e.To]; ok {
			continue
		}
		seenTarget[e.To] = struct{}{}
		uniqueTargetIDs = append(uniqueTargetIDs, e.To)
	}
	targetNodes := g.GetNodesByIDs(uniqueTargetIDs)

	initByClass := map[string]*graph.Node{}
	var toAdd []*graph.Edge
	for _, e := range candidateCalls {
		cls := targetNodes[e.To]
		if cls == nil || cls.Kind != graph.KindType || cls.Language != "python" {
			continue
		}
		initNode := resolvePythonInitMethod(g, cls, initByClass)
		if initNode == nil || e.From == initNode.ID {
			continue
		}
		key := graph.EdgeIdentity{
			From:     e.From,
			To:       initNode.ID,
			Kind:     graph.EdgeCalls,
			FilePath: e.FilePath,
			Line:     e.Line,
		}
		if existing[key] {
			continue
		}
		existing[key] = true
		crossRepo := e.CrossRepo
		if !crossRepo && initNode.RepoPrefix != "" && cls.RepoPrefix != "" && initNode.RepoPrefix != cls.RepoPrefix {
			crossRepo = true
		}
		edge := &graph.Edge{
			From:            e.From,
			To:              initNode.ID,
			Kind:            graph.EdgeCalls,
			FilePath:        e.FilePath,
			Line:            e.Line,
			CrossRepo:       crossRepo,
			Origin:          graph.OriginASTInferred,
			Confidence:      ConfidenceTyped,
			ConfidenceLabel: graph.ConfidenceLabelFor(graph.EdgeCalls, ConfidenceTyped),
			Meta:            map[string]any{"via": "constructor"},
		}
		StampSynthesizedTyped(edge, SynthPythonInit)
		toAdd = append(toAdd, edge)
		synthesized++
	}
	for _, edge := range toAdd {
		g.AddEdge(edge)
	}
	return synthesized
}

func resolvePythonInitMethod(g graph.Store, cls *graph.Node, cache map[string]*graph.Node) *graph.Node {
	if cls == nil {
		return nil
	}
	if cached, ok := cache[cls.ID]; ok {
		return cached
	}
	if direct := directPythonInitMethod(g, cls); direct != nil {
		cache[cls.ID] = direct
		return direct
	}

	// Subclass defines no __init__: walk resolved EdgeExtends breadth-first
	// (bounded and cycle-safe) to locate the nearest inherited Python __init__.
	visited := map[string]bool{cls.ID: true}
	frontier := []*graph.Node{cls}
	for depth := 0; depth < pythonInitMaxHierarchyDepth && len(frontier) > 0; depth++ {
		var next []*graph.Node
		for _, cur := range frontier {
			for _, e := range g.GetOutEdges(cur.ID) {
				if e == nil || e.Kind != graph.EdgeExtends || graph.IsUnresolvedTarget(e.To) {
					continue
				}
				if visited[e.To] {
					continue
				}
				visited[e.To] = true
				base := g.GetNode(e.To)
				if base == nil || base.Kind != graph.KindType || base.Language != "python" {
					continue
				}
				if cached, ok := cache[base.ID]; ok {
					if cached != nil {
						cache[cls.ID] = cached
						return cached
					}
					continue
				}
				if direct := directPythonInitMethod(g, base); direct != nil {
					cache[base.ID] = direct
					cache[cls.ID] = direct
					return direct
				}
				next = append(next, base)
			}
		}
		frontier = next
	}

	cache[cls.ID] = nil
	return nil
}

func directPythonInitMethod(g graph.Store, cls *graph.Node) *graph.Node {
	if cls == nil || cls.ID == "" {
		return nil
	}
	if m := g.GetNode(cls.ID + ".__init__"); m != nil && m.Kind == graph.KindMethod && m.Language == "python" && m.Name == "__init__" {
		return m
	}
	var best *graph.Node
	for _, e := range g.GetInEdges(cls.ID) {
		if e == nil || e.Kind != graph.EdgeMemberOf {
			continue
		}
		m := g.GetNode(e.From)
		if m == nil || m.Kind != graph.KindMethod || m.Language != "python" || m.Name != "__init__" {
			continue
		}
		if best == nil || m.ID < best.ID {
			best = m
		}
	}
	return best
}

// pickImportedPythonTypeCallee resolves a bare Python constructor call (`Foo()`)
// whose class was brought into scope by a file-level import (such as a relative
// `from .models import Foo`, whose EdgeImports targets `pkg/models.py`). It
// returns nil unless a single Python KindType candidate lives in a directly
// imported file.
func (r *Resolver) pickImportedPythonTypeCallee(callerFile string, candidates []*graph.Node) *graph.Node {
	if callerFile == "" {
		return nil
	}
	var pyTypes []*graph.Node
	for _, c := range candidates {
		if c != nil && c.Kind == graph.KindType && c.Language == "python" && c.FilePath != "" {
			pyTypes = append(pyTypes, c)
		}
	}
	if len(pyTypes) == 0 {
		return nil
	}
	importedFiles := map[string]bool{}
	var pyRelStems []string
	for _, imp := range r.callerOutEdges(callerFile) {
		if imp == nil || imp.Kind != graph.EdgeImports {
			continue
		}
		if stem, ok := strings.CutPrefix(imp.To, "unresolved::pyrel::"); ok {
			if stem != "" {
				pyRelStems = append(pyRelStems, stem)
			}
			continue
		}
		if graph.IsUnresolvedTarget(imp.To) {
			continue
		}
		if n := r.cachedGetNode(imp.To); n != nil && n.FilePath != "" {
			importedFiles[n.FilePath] = true
		}
	}
	if len(importedFiles) == 0 && len(pyRelStems) == 0 {
		return nil
	}
	matchesImport := func(filePath string) bool {
		if importedFiles[filePath] {
			return true
		}
		for _, stem := range pyRelStems {
			if pyRelStemMatchesFile(filePath, stem) {
				return true
			}
		}
		return false
	}
	var match *graph.Node
	for _, c := range pyTypes {
		if !matchesImport(c.FilePath) {
			continue
		}
		if match != nil && match.ID != c.ID {
			return nil
		}
		match = c
	}
	return match
}

func pyRelStemMatchesFile(filePath, stem string) bool {
	if filePath == "" || stem == "" {
		return false
	}
	for _, suffix := range []string{".py", ".pyi", "/__init__.py", "/__init__.pyi"} {
		if filePath == stem+suffix {
			return true
		}
	}
	return false
}
