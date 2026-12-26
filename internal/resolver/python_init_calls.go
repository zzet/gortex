package resolver

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

const (
	pythonInitMaxHierarchyDepth = 16
	pythonInitFileBatchSize     = 256
)

// ResolvePythonInitCalls counts a resolved call to a Python class (`V2()`,
// `mod.V1()`) as a call to its `__init__` method when the class defines or
// inherits one. The original edge to the class node stays intact so class
// usages and type navigation keep working, while coverage, get_callers, and
// impact also see callers reaching `__init__`.
func ResolvePythonInitCalls(g graph.Store) int {
	return resolvePythonInitCalls(g, nil)
}

// ResolvePythonInitCallsForFilesWithSelection puts back the `__init__` calls
// that a structural reparse of these files evicted, when their unchanged
// framework inputs do not schedule the registry. It reads only the calls the
// files make: the calls into their classes were not evicted.
func ResolvePythonInitCallsForFilesWithSelection(
	g graph.Store,
	files []string,
	selection FrameworkSynthesizerSelection,
) int {
	var python []string
	for _, file := range files {
		if isPythonSourcePath(file) {
			python = append(python, file)
		}
	}
	if len(python) == 0 || !selection.allows(SynthPythonInit) {
		return 0
	}
	return runLegacyFrameworkSynth(g, func(store graph.Store) int {
		return resolvePythonInitCalls(store, python)
	})
}

// resolvePythonInitCalls works on the calls of the given files, or on those
// the store shows if there are none.
func resolvePythonInitCalls(g graph.Store, files []string) int {
	if g == nil {
		return 0
	}

	existing, candidateCalls, targetNodes, synthesized := collectPythonInitCallEdges(g, files)
	if len(candidateCalls) == 0 {
		return synthesized
	}

	missingTargetIDs := make([]string, 0, len(candidateCalls))
	seenTarget := make(map[string]struct{}, len(candidateCalls))
	for _, e := range candidateCalls {
		if _, ok := targetNodes[e.To]; ok {
			continue
		}
		if _, ok := seenTarget[e.To]; ok {
			continue
		}
		seenTarget[e.To] = struct{}{}
		missingTargetIDs = append(missingTargetIDs, e.To)
	}
	if len(missingTargetIDs) > 0 {
		for id, node := range g.GetNodesByIDs(missingTargetIDs) {
			targetNodes[id] = node
		}
	}

	initByClass := map[string]*graph.Node{}
	scoped := isFrameworkScopedView(g)
	var affectedSites map[pythonInitCallSite]struct{}
	var callerIDs []string
	var seenCaller map[string]struct{}
	if scoped {
		affectedSites = make(map[pythonInitCallSite]struct{})
		seenCaller = make(map[string]struct{})
		for _, e := range candidateCalls {
			cls := targetNodes[e.To]
			if cls == nil || cls.Kind != graph.KindType || cls.Language != "python" {
				continue
			}
			affectedSites[pythonInitCallSite{from: e.From, filePath: e.FilePath, line: e.Line}] = struct{}{}
			if _, ok := seenCaller[e.From]; !ok {
				seenCaller[e.From] = struct{}{}
				callerIDs = append(callerIDs, e.From)
			}
		}
		if len(callerIDs) > 0 {
			reconcileScopedPythonInitEdges(g, callerIDs, affectedSites, targetNodes, initByClass, existing, &synthesized)
		}
	}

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

type pythonInitCallSite struct {
	from     string
	filePath string
	line     int
}

// reconcileScopedPythonInitEdges drops stale `python-init-call` edges at every
// evaluated call site whose computed `__init__` target changed or disappeared
// (for example when a subclass gains its own `__init__` or changes its base).
func reconcileScopedPythonInitEdges(
	g graph.Store,
	callerIDs []string,
	affectedSites map[pythonInitCallSite]struct{},
	targetNodes map[string]*graph.Node,
	initByClass map[string]*graph.Node,
	existing map[graph.EdgeIdentity]bool,
	synthesized *int,
) {
	outByCaller := graph.OutEdgesForNodes(g, callerIDs)
	synthBySite := make(map[pythonInitCallSite][]*graph.Edge)
	callsBySite := make(map[pythonInitCallSite][]*graph.Edge)
	for _, callerID := range callerIDs {
		for _, e := range outByCaller[callerID] {
			if e == nil || e.Kind != graph.EdgeCalls {
				continue
			}
			site := pythonInitCallSite{from: e.From, filePath: e.FilePath, line: e.Line}
			if _, ok := affectedSites[site]; !ok {
				continue
			}
			if IsSynthesizedBy(e, SynthPythonInit) {
				synthBySite[site] = append(synthBySite[site], e)
			} else if !graph.IsUnresolvedTarget(e.To) {
				callsBySite[site] = append(callsBySite[site], e)
			}
		}
	}
	if len(synthBySite) == 0 {
		return
	}

	var missingIDs []string
	seenMissing := make(map[string]struct{})
	for site := range synthBySite {
		for _, e := range callsBySite[site] {
			if _, ok := targetNodes[e.To]; ok {
				continue
			}
			if _, dup := seenMissing[e.To]; dup {
				continue
			}
			seenMissing[e.To] = struct{}{}
			missingIDs = append(missingIDs, e.To)
		}
	}
	if len(missingIDs) > 0 {
		for id, node := range g.GetNodesByIDs(missingIDs) {
			targetNodes[id] = node
		}
	}

	var toRemove []*graph.Edge
	for site, synthEdges := range synthBySite {
		desired := make(map[string]bool, len(callsBySite[site]))
		for _, e := range callsBySite[site] {
			cls := targetNodes[e.To]
			if cls == nil || cls.Kind != graph.KindType || cls.Language != "python" {
				continue
			}
			if initNode := resolvePythonInitMethod(g, cls, initByClass); initNode != nil && e.From != initNode.ID {
				desired[initNode.ID] = true
			}
		}
		for _, se := range synthEdges {
			id := graph.EdgeIdentityFor(se)
			if desired[se.To] {
				existing[id] = true
				continue
			}
			toRemove = append(toRemove, se)
			if existing[id] {
				delete(existing, id)
				if *synthesized > 0 {
					*synthesized--
				}
			}
		}
	}
	if len(toRemove) > 0 {
		graph.RemoveEdgesExact(g, toRemove)
	}
}

func unwrapFrameworkBatchStore(g graph.Store) graph.Store {
	if batch, ok := g.(*frameworkEdgeBatchStore); ok {
		return batch.Store
	}
	return g
}

func isFrameworkScopedView(g graph.Store) bool {
	_, ok := unwrapFrameworkBatchStore(g).(*frameworkScopedStore)
	return ok
}

func collectPythonInitCallEdges(g graph.Store, files []string) (map[graph.EdgeIdentity]bool, []*graph.Edge, map[string]*graph.Node, int) {
	existing := map[graph.EdgeIdentity]bool{}
	targetNodes := map[string]*graph.Node{}
	seenCandidate := map[graph.EdgeIdentity]bool{}
	var candidateCalls []*graph.Edge
	synthesized := 0

	considerEdge := func(e *graph.Edge, target *graph.Node) {
		if e == nil || e.Kind != graph.EdgeCalls {
			return
		}
		if IsSynthesizedBy(e, SynthPythonInit) {
			id := graph.EdgeIdentityFor(e)
			if !existing[id] {
				existing[id] = true
				synthesized++
			}
			return
		}
		if graph.IsUnresolvedTarget(e.To) {
			return
		}
		if strings.HasSuffix(e.To, ".__init__") {
			existing[graph.EdgeIdentityFor(e)] = true
		}
		if e.FilePath != "" && !isPythonSourcePath(e.FilePath) {
			return
		}
		id := graph.EdgeIdentityFor(e)
		if seenCandidate[id] {
			return
		}
		seenCandidate[id] = true
		candidateCalls = append(candidateCalls, e)
		if target != nil {
			targetNodes[target.ID] = target
		}
	}

	if isFrameworkScopedView(g) {
		for e := range g.EdgesByKind(graph.EdgeCalls) {
			considerEdge(e, nil)
		}
		// When a base class file changes in an incremental run, subclasses in
		// unchanged files inherit its `__init__`, so their callers need to be
		// re-evaluated without widening to a whole-store scan.
		var changedPyTypes []string
		for n := range g.NodesByKind(graph.KindType) {
			if n != nil && n.Kind == graph.KindType && n.Language == "python" {
				changedPyTypes = append(changedPyTypes, n.ID)
			}
		}
		if subclassIDs := collectPythonSubclassesWithoutDirectInit(g, changedPyTypes); len(subclassIDs) > 0 {
			inBySub := g.GetInEdgesByNodeIDs(subclassIDs)
			for _, subID := range subclassIDs {
				for _, e := range inBySub[subID] {
					considerEdge(e, nil)
				}
			}
		}
		return existing, candidateCalls, targetNodes, synthesized
	}

	pyFiles, hasFileNodes := files, len(files) > 0
	if !hasFileNodes {
		seenFiles := map[string]struct{}{}
		for f := range g.NodesByKind(graph.KindFile) {
			if f == nil {
				continue
			}
			hasFileNodes = true
			fp := f.FilePath
			if fp == "" {
				fp = f.ID
			}
			if f.Language != "python" && !isPythonSourcePath(fp) {
				continue
			}
			if _, dup := seenFiles[fp]; dup {
				continue
			}
			seenFiles[fp] = struct{}{}
			pyFiles = append(pyFiles, fp)
		}
	}
	if hasFileNodes {
		if len(pyFiles) == 0 {
			return existing, nil, targetNodes, 0
		}
		base := unwrapFrameworkBatchStore(g)
		for start := 0; start < len(pyFiles); start += pythonInitFileBatchSize {
			end := start + pythonInitFileBatchSize
			if end > len(pyFiles) {
				end = len(pyFiles)
			}
			for row := range graph.EdgesInScopeSeq(base, nil, pyFiles[start:end], graph.EdgeCalls) {
				considerEdge(row.Edge, row.Target)
			}
		}
		return existing, candidateCalls, targetNodes, synthesized
	}

	for e := range g.EdgesByKind(graph.EdgeCalls) {
		considerEdge(e, nil)
	}
	return existing, candidateCalls, targetNodes, synthesized
}

func collectPythonSubclassesWithoutDirectInit(g graph.Store, baseTypeIDs []string) []string {
	if len(baseTypeIDs) == 0 {
		return nil
	}
	visited := make(map[string]bool, len(baseTypeIDs))
	frontier := make([]string, 0, len(baseTypeIDs))
	for _, id := range baseTypeIDs {
		if id == "" || visited[id] {
			continue
		}
		visited[id] = true
		frontier = append(frontier, id)
	}
	var subclasses []string
	for depth := 0; depth < pythonInitMaxHierarchyDepth && len(frontier) > 0; depth++ {
		inByBase := g.GetInEdgesByNodeIDs(frontier)
		var candIDs []string
		for _, baseID := range frontier {
			for _, e := range inByBase[baseID] {
				if e == nil || e.Kind != graph.EdgeExtends || e.From == "" || visited[e.From] {
					continue
				}
				visited[e.From] = true
				candIDs = append(candIDs, e.From)
			}
		}
		if len(candIDs) == 0 {
			break
		}
		nodes := g.GetNodesByIDs(candIDs)
		var next []string
		for _, id := range candIDs {
			sub := nodes[id]
			if sub == nil || sub.Kind != graph.KindType || sub.Language != "python" {
				continue
			}
			if directPythonInitMethod(g, sub) != nil {
				continue
			}
			subclasses = append(subclasses, id)
			next = append(next, id)
		}
		frontier = next
	}
	return subclasses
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
		if isPythonClassNode(c) {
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
	for _, c := range candidates {
		if c != nil && c.Kind == graph.KindFunction && matchesImport(c.FilePath) {
			return nil // the file may have imported this function instead
		}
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

// isPythonClassNode reports whether n is a Python class in a file. The node that
// all uses of a decorator share is a type as well, but no class.
func isPythonClassNode(n *graph.Node) bool {
	return n != nil && n.Kind == graph.KindType && n.Language == "python" && n.FilePath != "" &&
		n.Meta["kind"] != "annotation"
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
