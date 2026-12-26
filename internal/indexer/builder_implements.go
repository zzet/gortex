package indexer

import (
	"sort"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/resolver"
)

type closureInterface struct {
	language string
	methods  []string
}

type closureType struct {
	language string
	methods  map[string]struct{}
}

// recordStructuralImplements records structural interfaces and types (with
// their method names) from one target-file extraction so a commit layer can
// locate matching counterparts in the layer below without scanning the whole
// repository.
func (r *closureRefs) recordStructuralImplements(result *parser.ExtractionResult) {
	if result == nil {
		return
	}
	methodNames := make(map[string]string)
	var fileTypes map[string]*closureType
	for _, node := range result.Nodes {
		if node == nil || node.ID == "" {
			continue
		}
		if node.Kind == graph.KindMethod && node.Name != "" {
			methodNames[node.ID] = node.Name
		}
		if !resolver.ImplementsByMethodSetLanguage(node.Language) {
			continue
		}
		if node.Kind == graph.KindInterface {
			if methods := resolver.InterfaceMethodNames(node.Meta); len(methods) > 0 {
				r.ifaces = append(r.ifaces, closureInterface{
					language: node.Language,
					methods:  methods,
				})
			}
		}
		if node.Kind == graph.KindType || node.Kind == graph.KindInterface {
			if fileTypes == nil {
				fileTypes = make(map[string]*closureType)
			}
			fileTypes[node.ID] = &closureType{
				language: node.Language,
				methods:  make(map[string]struct{}),
			}
		}
	}
	if len(fileTypes) == 0 {
		return
	}
	for _, edge := range result.Edges {
		if edge == nil || edge.Kind != graph.EdgeMemberOf {
			continue
		}
		name, ok := methodNames[edge.From]
		if !ok {
			continue
		}
		if typ, ok := fileTypes[edge.To]; ok {
			typ.methods[name] = struct{}{}
		}
	}
	for id, typ := range fileTypes {
		if len(typ.methods) == 0 {
			continue
		}
		if r.types == nil {
			r.types = make(map[string]*closureType)
		}
		r.types[id] = typ
	}
}

// collectStructuralImplements widens a commit layer's closure across
// structural (method-set) implements pairs that have no existing edge yet:
//
//   - For each interface the commit adds or modifies, find existing types in
//     the base layer that have ALL of its required methods and add their files
//     to dependents (so the type's file is re-derived, compared, and kept
//     claimed with all of its existing links preserved).
//   - For each type the commit adds or modifies, find existing interfaces in
//     the base layer whose required methods the type satisfies and add their
//     files to declared (reading the interface is enough because the
//     implements edge belongs to the type's file).
//
// Only runs for commit layers so interactive saves are not slowed down.
func (w *closureWalk) collectStructuralImplements(
	ifaces []closureInterface,
	types map[string]*closureType,
	dependents, declared map[string]struct{},
) {
	if w.req.Identity.GenerationKind != CommitLayerGenerationKind {
		return
	}
	if len(ifaces) > 0 {
		w.collectSatisfyingBaseTypes(ifaces, dependents)
		if w.err != nil {
			return
		}
	}
	if len(types) > 0 {
		w.collectSatisfiedBaseInterfaces(types, declared)
	}
}

func (w *closureWalk) collectSatisfyingBaseTypes(
	ifaces []closureInterface,
	dependents map[string]struct{},
) {
	methodNodesCache := make(map[string][]*graph.Node)
	lookupMethodNodes := func(name string) []*graph.Node {
		if cached, ok := methodNodesCache[name]; ok {
			return cached
		}
		raw := w.findNodesByName(name)
		if w.err != nil {
			return nil
		}
		filtered := make([]*graph.Node, 0, len(raw))
		for _, node := range raw {
			if node == nil || node.Kind != graph.KindMethod || node.ID == "" {
				continue
			}
			if node.RepoPrefix != "" && node.RepoPrefix != w.req.RepoPrefix {
				continue
			}
			if !resolver.ImplementsByMethodSetLanguage(node.Language) {
				continue
			}
			filtered = append(filtered, node)
		}
		methodNodesCache[name] = filtered
		return filtered
	}

	typeMethodsCache := make(map[string]map[string]struct{})
	ensureTypeMethods := func(ownerIDs []string) {
		var missing []string
		for _, id := range ownerIDs {
			if _, ok := typeMethodsCache[id]; !ok {
				missing = append(missing, id)
			}
		}
		if len(missing) == 0 {
			return
		}
		sort.Strings(missing)
		inEdges := w.req.Base.GetInEdgesByNodeIDs(missing)
		var methodIDs []string
		memberMap := make(map[string][]string, len(missing))
		for _, ownerID := range missing {
			typeMethodsCache[ownerID] = make(map[string]struct{})
			for _, edge := range inEdges[ownerID] {
				if edge == nil || edge.Kind != graph.EdgeMemberOf || edge.From == "" {
					continue
				}
				memberMap[ownerID] = append(memberMap[ownerID], edge.From)
				methodIDs = append(methodIDs, edge.From)
			}
		}
		if len(methodIDs) == 0 {
			return
		}
		nodes := w.req.Base.GetNodesByIDs(methodIDs)
		for ownerID, ids := range memberMap {
			set := typeMethodsCache[ownerID]
			for _, id := range ids {
				if n := nodes[id]; n != nil && n.Kind == graph.KindMethod && n.Name != "" {
					set[n.Name] = struct{}{}
				}
			}
		}
	}

	for _, iface := range ifaces {
		if len(iface.methods) == 0 {
			continue
		}
		var anchorNodes []*graph.Node
		zeroHit := false
		for _, methodName := range iface.methods {
			nodes := lookupMethodNodes(methodName)
			if w.err != nil {
				return
			}
			if len(nodes) == 0 {
				zeroHit = true
				break
			}
			if anchorNodes == nil || len(nodes) < len(anchorNodes) {
				anchorNodes = nodes
			}
		}
		if zeroHit || len(anchorNodes) == 0 {
			continue
		}
		anchorIDs := make([]string, 0, len(anchorNodes))
		for _, node := range anchorNodes {
			anchorIDs = append(anchorIDs, node.ID)
		}
		outEdges := w.req.Base.GetOutEdgesByNodeIDs(anchorIDs)
		ownerIDSet := make(map[string]struct{})
		for _, id := range anchorIDs {
			for _, edge := range outEdges[id] {
				if edge == nil || edge.Kind != graph.EdgeMemberOf || edge.To == "" {
					continue
				}
				ownerIDSet[edge.To] = struct{}{}
			}
		}
		if len(ownerIDSet) == 0 {
			continue
		}
		ownerIDs := make([]string, 0, len(ownerIDSet))
		for id := range ownerIDSet {
			ownerIDs = append(ownerIDs, id)
		}
		sort.Strings(ownerIDs)
		owners := w.req.Base.GetNodesByIDs(ownerIDs)
		var candidates []*graph.Node
		candidateIDs := make([]string, 0, len(ownerIDs))
		for _, id := range ownerIDs {
			owner := owners[id]
			if owner == nil || owner.FilePath == "" {
				continue
			}
			if owner.Kind != graph.KindType && owner.Kind != graph.KindInterface {
				continue
			}
			if owner.RepoPrefix != "" && owner.RepoPrefix != w.req.RepoPrefix {
				continue
			}
			if !resolver.ImplementsByMethodSetLanguage(owner.Language) ||
				!resolver.MethodSetGuessAllowed(owner.Language, iface.language) {
				continue
			}
			candidates = append(candidates, owner)
			candidateIDs = append(candidateIDs, id)
		}
		if len(candidates) == 0 {
			continue
		}
		if len(iface.methods) == 1 {
			for _, owner := range candidates {
				dependents[owner.FilePath] = struct{}{}
			}
			continue
		}
		ensureTypeMethods(candidateIDs)
		for _, owner := range candidates {
			have := typeMethodsCache[owner.ID]
			matches := true
			for _, required := range iface.methods {
				if _, ok := have[required]; !ok {
					matches = false
					break
				}
			}
			if matches {
				dependents[owner.FilePath] = struct{}{}
			}
		}
	}
}

func (w *closureWalk) collectSatisfiedBaseInterfaces(
	types map[string]*closureType,
	declared map[string]struct{},
) {
	typeList := make([]*closureType, 0, len(types))
	for _, typ := range types {
		typeList = append(typeList, typ)
	}
	for node := range w.req.Base.NodesByKind(graph.KindInterface) {
		if w.ctx != nil {
			if err := w.ctx.Err(); err != nil {
				w.err = err
				return
			}
		}
		if node == nil || node.FilePath == "" {
			continue
		}
		if node.RepoPrefix != "" && node.RepoPrefix != w.req.RepoPrefix {
			continue
		}
		if !resolver.ImplementsByMethodSetLanguage(node.Language) {
			continue
		}
		methods := resolver.InterfaceMethodNames(node.Meta)
		if len(methods) == 0 {
			continue
		}
		for _, typ := range typeList {
			if !resolver.MethodSetGuessAllowed(typ.language, node.Language) {
				continue
			}
			if len(typ.methods) < len(methods) {
				continue
			}
			matches := true
			for _, required := range methods {
				if _, ok := typ.methods[required]; !ok {
					matches = false
					break
				}
			}
			if matches {
				declared[node.FilePath] = struct{}{}
				break
			}
		}
	}
}
