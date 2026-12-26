package resolver

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// phpOverrideDispatchCap bounds how many overrides a single ambiguous PHP
// call may fan out to. A name shared by more definitions than this is too
// generic to attribute confidently, so the call is left ambiguous.
const phpOverrideDispatchCap = 8

// resolvePHPOverrideDispatch binds ambiguous PHP member / scoped calls that
// static resolution left unresolved, using the class hierarchy:
//
//   - scope_kind parent|self  → the enclosing class's ancestor chain is
//     walked to the nearest type declaring the method (a precise single
//     bind). This makes parent::__construct() resolve through a multi-level
//     extends chain, not only the direct parent.
//   - plain member calls       → when the same-name candidates form an
//     override family related through the hierarchy (a common interface /
//     abstract base / used trait), the call fans out to every override — the
//     fan-out-to-implementations semantics a language server presents.
//
// Edges land at the ast_inferred tier (visible in default find_usages, unlike
// the speculative Java analogue) because the PHP dispatch surface is the
// primary recall source for the language and the relatedness gate keeps
// precision high: an untyped receiver whose candidates share no common
// ancestor is left unresolved rather than sprayed repo-wide. Runs AFTER the
// cross-package guard so its edges are never reverted. PHP-only.
func (r *Resolver) resolvePHPOverrideDispatch() int {
	return r.resolvePHPOverrideDispatchCandidates(r.collectOverrideDispatchCandidates())
}

// ResolvePHPOverrideDispatchInFiles fans out unresolved PHP member calls in
// files. Incremental resolution does not run the whole-graph dispatch tail,
// and a deletion importer's reparse has to reach the same fan-out a full
// index records for those files.
func (r *Resolver) ResolvePHPOverrideDispatchInFiles(files []string) int {
	if r == nil || len(files) == 0 {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	set := make(map[string]struct{}, len(files))
	for _, file := range files {
		if file != "" {
			set[file] = struct{}{}
		}
	}
	r.phpDispatchFiles = set
	r.phpDispatchLazy = newPHPLazyHierarchy(r)
	r.phpDispatchDirect, r.phpDispatchClosure = r.phpDispatchLazy.direct, r.phpDispatchLazy.closure
	r.phpDispatchHierarchyBuilt = true
	defer func() {
		r.phpDispatchFiles = nil
		r.phpDispatchDirect, r.phpDispatchClosure = nil, nil
		r.phpDispatchHierarchyBuilt = false
		r.phpDispatchLazy = nil
	}()
	// The importers' own call edges, not the whole unresolved census. A
	// deletion reparse has already read these files; the census grows with
	// the index and then filters back down to the same files.
	scope := r.loadPHPDispatchScope()
	n := r.resolvePHPOverrideDispatchCandidates(overrideDispatchCandidates{exact: true, direct: r.phpDispatchFileCalls(scope, true)})
	// The first pass rewrites and adds call edges. The heuristic step and
	// the sibling restore inspect those writes, so the out-edge snapshot is
	// refreshed once after that pass. A pass that changed nothing leaves the
	// snapshot current. The file-node list is not read again.
	if n > 0 {
		scope.reload(r.graph)
	}
	if heuristic := r.heuristicPHPDispatchEdges(scope); len(heuristic) > 0 {
		n += r.resolvePHPOverrideDispatchCandidates(overrideDispatchCandidates{exact: true, direct: heuristic})
		scope.reload(r.graph)
	}
	n += r.restorePHPInterfaceOverrideSiblings(scope)
	return n
}

// phpDispatchScope is the file nodes and out-edges of one scoped dispatch.
type phpDispatchScope struct {
	ids  []string
	outs map[string][]*graph.Edge
}

func (r *Resolver) loadPHPDispatchScope() phpDispatchScope {
	if r == nil || r.graph == nil || len(r.phpDispatchFiles) == 0 {
		return phpDispatchScope{}
	}
	var ids []string
	for file := range r.phpDispatchFiles {
		for _, node := range r.graph.GetFileNodes(file) {
			if node != nil && node.ID != "" {
				ids = append(ids, node.ID)
			}
		}
	}
	return phpDispatchScope{ids: ids, outs: graph.OutEdgesForNodes(r.graph, ids)}
}

func (s *phpDispatchScope) reload(g graph.Store) {
	if s == nil || g == nil {
		return
	}
	s.outs = graph.OutEdgesForNodes(g, s.ids)
}

// phpDispatchFileCalls returns call edges recorded in the scoped files.
// unresolvedOnly keeps the unresolved member calls the census used to supply.
func (r *Resolver) phpDispatchFileCalls(scope phpDispatchScope, unresolvedOnly bool) []*graph.Edge {
	if r == nil || len(r.phpDispatchFiles) == 0 {
		return nil
	}
	var edges []*graph.Edge
	for _, outs := range scope.outs {
		for _, edge := range outs {
			if edge == nil || edge.Kind != graph.EdgeCalls || edge.IsSpeculative() {
				continue
			}
			if _, ok := r.phpDispatchFiles[edge.FilePath]; !ok {
				continue
			}
			if unresolvedOnly && (!graph.IsUnresolvedTarget(edge.To) || javaUnresolvedMemberName(edge.To) == "") {
				continue
			}
			edges = append(edges, edge)
		}
	}
	return edges
}

// restorePHPInterfaceOverrideSiblings adds the override fan-out a full index
// records for a call that incremental resolution already bound through an
// interface property. The first resolve can leave that call unresolved, so
// dispatch fans it out; a deletion reparse sees the finished hierarchy, binds
// the interface method, and the unresolved census then skips the call. The
// confirmed or property bind stays, and a sibling is added only when this
// caller does not already have that target, which is the whole-graph
// idempotency rule.
func (r *Resolver) restorePHPInterfaceOverrideSiblings(scope phpDispatchScope) int {
	if r == nil || r.graph == nil || len(r.phpDispatchFiles) == 0 {
		return 0
	}
	_, closure := r.phpDispatchHierarchy()
	n := 0
	for _, outs := range scope.outs {
		present := make(map[string]struct{}, len(outs))
		for _, edge := range outs {
			if edge != nil && edge.Kind == graph.EdgeCalls && edge.To != "" {
				present[edge.To] = struct{}{}
			}
		}
		for _, edge := range outs {
			if edge == nil || edge.Kind != graph.EdgeCalls || edge.IsSpeculative() || edge.Line <= 0 {
				continue
			}
			if graph.IsUnresolvedTarget(edge.To) {
				continue
			}
			target := r.cachedGetNode(edge.To)
			if target == nil || target.Kind != graph.KindMethod || target.Name == "" {
				continue
			}
			if !r.phpReceiverIsInterface(target) {
				continue
			}
			repo := r.callerRepoPrefix(edge)
			cands := phpOverrideCandidates(r.cachedFindNodesByNameInRepo(target.Name, repo))
			r.phpPrepareCandidateTypes(cands)
			if len(cands) < 2 || len(cands) > phpOverrideDispatchCap || !javaOverridesRelated(cands, closure) {
				continue
			}
			for _, cand := range cands {
				if cand == nil || cand.ID == edge.To {
					continue
				}
				if _, exists := present[cand.ID]; exists {
					continue
				}
				meta := map[string]any{"dispatch": "override"}
				if path := phpEdgeMetaString(edge, "php_property_path"); path != "" {
					meta["php_property_path"] = path
				}
				if root := phpEdgeMetaString(edge, "php_property_root"); root != "" {
					meta["php_property_root"] = root
				}
				r.graph.AddEdge(&graph.Edge{
					From: edge.From, To: cand.ID, Kind: graph.EdgeCalls,
					FilePath: edge.FilePath, Line: edge.Line,
					Origin:     graph.OriginASTInferred,
					Confidence: phpDispatchConfidence,
					Meta:       meta,
				})
				present[cand.ID] = struct{}{}
				n++
			}
		}
	}
	return n
}

func (r *Resolver) phpReceiverIsInterface(method *graph.Node) bool {
	if method == nil {
		return false
	}
	recv := nodeReceiverType(method)
	if recv == "" {
		return false
	}
	repo := method.RepoPrefix
	for _, node := range r.cachedFindNodesByNameInRepo(recv, repo) {
		if node != nil && node.Kind == graph.KindInterface && node.Name == recv {
			return true
		}
	}
	return false
}

// heuristicPHPDispatchEdges returns resolved PHP member calls in the scoped
// files that a name-only bind produced. A fresh index leaves those calls
// unresolved and fans them out; the incremental resolver can bind one
// candidate, and the unresolved census would then skip the call.
func (r *Resolver) heuristicPHPDispatchEdges(scope phpDispatchScope) []*graph.Edge {
	if r == nil || len(r.phpDispatchFiles) == 0 {
		return nil
	}
	var edges []*graph.Edge
	for _, outs := range scope.outs {
		for _, edge := range outs {
			if edge == nil || edge.Kind != graph.EdgeCalls || edge.IsSpeculative() {
				continue
			}
			if graph.IsUnresolvedTarget(edge.To) || edge.Meta != nil && edge.Meta["dispatch"] == "override" {
				continue
			}
			switch edge.Origin {
			case graph.OriginASTResolved, graph.OriginLSPResolved, graph.OriginLSPDispatch:
				continue
			}
			if edge.Meta != nil && edge.Meta["semantic_source"] != nil {
				continue
			}
			if n := r.cachedGetNode(edge.To); n == nil || n.Kind != graph.KindMethod {
				continue
			}
			edges = append(edges, edge)
		}
	}
	return edges
}

func (r *Resolver) resolvePHPOverrideDispatchCandidates(candidates overrideDispatchCandidates) int {
	g := r.graph
	if g == nil {
		return 0
	}
	direct, closure := r.phpDispatchHierarchy()

	type job struct {
		edge   *graph.Edge
		single *graph.Node // scope-bind target; nil for a fan-out job
		base   *graph.Node
		others []*graph.Node
	}
	var jobs []job

	// Collect first — mutating the graph while ranging EdgesByKind is unsafe.
	for e := range candidates.phpEdges(g) {
		if e == nil || e.Kind != graph.EdgeCalls || e.IsSpeculative() {
			continue
		}
		// Scoped warm pass: an unchanged repo's calls were already dispatched (or
		// left ambiguous) by a prior full pass over the same hierarchy, so only
		// reconsider the changed repos' calls.
		if !r.edgeFromInScope(e.From) {
			continue
		}
		if len(r.phpDispatchFiles) > 0 {
			if _, ok := r.phpDispatchFiles[e.FilePath]; !ok {
				continue
			}
		}
		name := javaUnresolvedMemberName(e.To)
		if name == "" && len(r.phpDispatchFiles) > 0 {
			if target := r.cachedGetNode(e.To); target != nil {
				name = target.Name
			}
		}
		if name == "" || strings.HasSuffix(name, ".<init>") {
			continue
		}
		if phpEdgeMetaString(e, "php_property_path") != "" {
			if _, known := r.phpPropertyCallTarget(e, name); known {
				continue
			}
		}
		// SQLite joined caller language in the compact census. Only scope-chain
		// binding needs the full caller node; adapters without exact lookup retain
		// the historical language gate here.
		var caller *graph.Node
		if !candidates.exact {
			caller = r.cachedGetNode(e.From)
			if caller == nil || caller.Language != "php" {
				continue
			}
		}
		repo := r.callerRepoPrefix(e)

		// Scope path: parent:: / self:: / static:: bind precisely up the
		// enclosing class's ancestor chain.
		// Equal short names can hide a valid, fully-qualified parent chain.
		// The full pass skips when the store-wide hierarchy is empty. The
		// scoped pass cannot answer that without walking every type, so it
		// loads only the names this call asks about and lets a missing
		// parent chain fail the inherited lookup and the relatedness gate.
		if r.phpDispatchLazy == nil && len(direct) == 0 && phpEdgeMetaString(e, "scope_kind") != "parent" {
			continue
		}
		if sk := phpEdgeMetaString(e, "scope_kind"); sk == "parent" || sk == "self" {
			if caller == nil {
				caller = r.cachedGetNode(e.From)
			}
			if caller == nil || caller.Language != "php" {
				continue
			}
			encloser := phpEnclosingClass(caller)
			if encloser == "" {
				continue
			}
			var target *graph.Node
			if sk == "parent" {
				classID := strings.TrimSuffix(caller.ID, "."+caller.Name)
				parent, ok := r.phpParentID(classID)
				if !ok {
					continue
				}
				chain, _ := r.phpAncestorChain(parent)
			parentChain:
				for _, level := range chain {
					if level.kind == "interface" {
						continue // parent:: requires an implementation, not an interface declaration.
					}
					for _, id := range level.ids {
						m := r.cachedGetNode(id + "." + name)
						if m == nil || m.Language != "php" || m.Kind != graph.KindMethod {
							continue
						}
						if target != nil && target.ID != m.ID {
							target = nil // Conflicting traits cannot be picked by iteration order.
							break parentChain
						}
						target = m
					}
					if target != nil {
						break
					}
				}
			} else {
				target = r.nearestPHPMethod(name, []string{encloser}, direct, repo)
			}
			if target != nil && target.ID != e.From {
				jobs = append(jobs, job{edge: e, single: target})
			}
			continue
		}

		// Receiver-directed path: the extractor typed the receiver
		// (`$this->m()`, a typed property / parameter, `$v = new Foo`,
		// `Foo::m()`), so the call binds to the method that type declares —
		// or, when the type inherits it, to the nearest ancestor declaring
		// it. This is a single precise bind, not a fan-out: the receiver's
		// static type is stated by the source, so there is nothing to guess.
		// The generic resolver already binds the case where the receiver type
		// declares the method itself; this pass exists for the inherited case,
		// which a same-receiver name match cannot see.
		if rt := edgeReceiverType(e); rt != "" {
			if phpEdgeMetaString(e, "receiver_fqn") != "" {
				continue // The FQN path already resolved or conservatively rejected it.
			}
			if base := phpBaseTypeName(rt); base != "" {
				if target := r.nearestPHPMethod(name, []string{base}, direct, repo); target != nil && target.ID != e.From {
					jobs = append(jobs, job{edge: e, single: target})
				}
			}
			// A typed receiver that resolved to nothing stays unresolved: a
			// name-only fan-out would contradict the type the source declared.
			continue
		}

		// Fan-out path: a plain member call whose same-name candidates are an
		// override family related through the hierarchy.
		cands := phpOverrideCandidates(r.cachedFindNodesByNameInRepo(name, repo))
		if len(cands) < 2 || len(cands) > phpOverrideDispatchCap {
			continue
		}
		r.phpPrepareCandidateTypes(cands)
		if !javaOverridesRelated(cands, closure) {
			continue
		}
		jobs = append(jobs, job{edge: e, base: cands[0], others: cands[1:]})
	}

	n := 0
	for _, j := range jobs {
		if j.single != nil {
			if j.edge.To == j.single.ID {
				continue
			}
			oldTo := j.edge.To
			j.edge.To = j.single.ID
			j.edge.Origin = graph.OriginASTInferred
			if j.edge.Confidence < phpDispatchConfidence {
				j.edge.Confidence = phpDispatchConfidence
			}
			delete(phpEnsureMeta(j.edge), "guard_reverted")
			if edgeReceiverType(j.edge) != "" {
				phpEnsureMeta(j.edge)["dispatch"] = "receiver"
			} else {
				phpEnsureMeta(j.edge)["dispatch"] = "scope"
			}
			if !r.applyReindexEdges([]graph.EdgeReindex{{Edge: j.edge, OldTo: oldTo}}) {
				break
			}
			n++
			continue
		}
		oldTo := j.edge.To
		j.edge.To = j.base.ID
		j.edge.Origin = graph.OriginASTInferred
		j.edge.Confidence = phpDispatchConfidence
		delete(phpEnsureMeta(j.edge), "guard_reverted")
		phpEnsureMeta(j.edge)["dispatch"] = "override"
		if !r.applyReindexEdges([]graph.EdgeReindex{{Edge: j.edge, OldTo: oldTo}}) {
			break
		}
		n++
		for _, o := range j.others {
			if phpEdgeExists(g, j.edge.From, o.ID, j.edge.Line, len(r.phpDispatchFiles) > 0) {
				continue // idempotent: the extra override edge is already present
			}
			g.AddEdge(&graph.Edge{
				From: j.edge.From, To: o.ID, Kind: graph.EdgeCalls,
				FilePath: j.edge.FilePath, Line: j.edge.Line,
				Origin:     graph.OriginASTInferred,
				Confidence: phpDispatchConfidence,
				Meta:       map[string]any{"dispatch": "override"},
			})
			n++
		}
	}
	return n
}

// phpDispatchConfidence is the confidence stamped on a dispatch-resolved edge
// — in the ast_inferred band so DefaultOriginFor agrees with the explicit
// Origin and the read path keeps the edge visible.
const phpDispatchConfidence = 0.7

func (r *Resolver) phpDispatchHierarchy() (direct, closure map[string]map[string]bool) {
	if r != nil && r.phpDispatchHierarchyBuilt {
		return r.phpDispatchDirect, r.phpDispatchClosure
	}
	return r.phpTypeHierarchy()
}

// phpTypeHierarchy builds the PHP class hierarchy: `direct` maps each type's
// simple name to its DIRECT parents (superclass via scope_parent, implemented
// / extended interfaces via scope_interfaces, used traits via EdgeExtends),
// and `closure` is the transitive ancestor set used by the relatedness gate.
func (r *Resolver) phpTypeHierarchy() (direct, closure map[string]map[string]bool) {
	g := r.graph
	direct = map[string]map[string]bool{}
	add := func(child, parent string) {
		child = phpBaseTypeName(child)
		parent = phpBaseTypeName(parent)
		if child == "" || parent == "" || child == parent {
			return
		}
		set := direct[child]
		if set == nil {
			set = map[string]bool{}
			direct[child] = set
		}
		set[parent] = true
	}
	for _, kind := range []graph.NodeKind{graph.KindType, graph.KindInterface} {
		for n := range g.NodesByKind(kind) {
			if n == nil || n.Language != "php" || n.Name == "" || n.Meta == nil {
				continue
			}
			if p, ok := n.Meta[MetaScopeParentClass].(string); ok {
				add(n.Name, p)
			}
			if ifaces, ok := n.Meta["scope_interfaces"].(string); ok && ifaces != "" {
				for _, iface := range strings.Split(ifaces, ",") {
					add(n.Name, iface)
				}
			}
		}
	}
	// Trait `use` (and any other extends-shaped) relationship is a graph edge.
	for e := range graph.EdgesLightSeq(g, graph.EdgeExtends) {
		if e == nil {
			continue
		}
		from := r.cachedGetNode(e.From)
		if from == nil || from.Language != "php" || from.Name == "" {
			continue
		}
		add(from.Name, phpEdgeTargetName(g, e.To))
	}
	if len(direct) == 0 {
		return direct, nil
	}
	closure = make(map[string]map[string]bool, len(direct))
	var visit func(t string, acc, seen map[string]bool)
	visit = func(t string, acc, seen map[string]bool) {
		for p := range direct[t] {
			if seen[p] {
				continue
			}
			seen[p] = true
			acc[p] = true
			visit(p, acc, seen)
		}
	}
	for t := range direct {
		acc := map[string]bool{}
		visit(t, acc, map[string]bool{t: true})
		closure[t] = acc
	}
	return direct, closure
}

// phpLazyHierarchy loads the PHP parent chain of the names a scoped dispatch
// asks about. Each name reads the matching types and interfaces, their parent
// and interface meta, and their extends edges, then follows those parents.
type phpLazyHierarchy struct {
	r       *Resolver
	direct  map[string]map[string]bool
	closure map[string]map[string]bool
	seen    map[string]bool
}

func newPHPLazyHierarchy(r *Resolver) *phpLazyHierarchy {
	return &phpLazyHierarchy{
		r:       r,
		direct:  map[string]map[string]bool{},
		closure: map[string]map[string]bool{},
		seen:    map[string]bool{},
	}
}

func (r *Resolver) phpPrepareTypes(names ...string) {
	if r == nil || r.phpDispatchLazy == nil {
		return
	}
	r.phpDispatchLazy.prepare(names...)
}

func (r *Resolver) phpPrepareCandidateTypes(cands []*graph.Node) {
	if r == nil || r.phpDispatchLazy == nil || len(cands) == 0 {
		return
	}
	names := make([]string, 0, len(cands))
	for _, cand := range cands {
		if recv := nodeReceiverType(cand); recv != "" {
			names = append(names, recv)
		}
	}
	r.phpDispatchLazy.prepare(names...)
}

func (h *phpLazyHierarchy) prepare(names ...string) {
	if h == nil {
		return
	}
	for _, name := range names {
		h.load(phpBaseTypeName(name))
	}
	for _, name := range names {
		h.fillClosure(phpBaseTypeName(name))
	}
}

func (h *phpLazyHierarchy) add(child, parent string) {
	child = phpBaseTypeName(child)
	parent = phpBaseTypeName(parent)
	if child == "" || parent == "" || child == parent {
		return
	}
	set := h.direct[child]
	if set == nil {
		set = map[string]bool{}
		h.direct[child] = set
	}
	set[parent] = true
}

func (h *phpLazyHierarchy) load(name string) {
	if h == nil || h.r == nil || h.r.graph == nil || name == "" || h.seen[name] {
		return
	}
	h.seen[name] = true
	var parents []string
	for _, n := range h.r.cachedFindNodesByNameWithStubs(name) {
		if n == nil || n.Language != "php" || n.Name != name {
			continue
		}
		if n.Kind != graph.KindType && n.Kind != graph.KindInterface {
			continue
		}
		if graph.IsStub(n.ID) || graph.IsUnresolvedTarget(n.ID) {
			continue
		}
		if n.Meta != nil {
			if p, ok := n.Meta[MetaScopeParentClass].(string); ok {
				parents = append(parents, p)
			}
			if ifaces, ok := n.Meta["scope_interfaces"].(string); ok && ifaces != "" {
				parents = append(parents, strings.Split(ifaces, ",")...)
			}
		}
		for _, edge := range h.r.graph.GetOutEdges(n.ID) {
			if edge == nil || edge.Kind != graph.EdgeExtends {
				continue
			}
			parents = append(parents, phpEdgeTargetName(h.r.graph, edge.To))
		}
	}
	for _, parent := range parents {
		h.add(name, parent)
		h.load(phpBaseTypeName(parent))
	}
}

func (h *phpLazyHierarchy) fillClosure(name string) {
	if h == nil || name == "" {
		return
	}
	if _, ok := h.closure[name]; ok {
		return
	}
	acc := map[string]bool{}
	var visit func(t string, seen map[string]bool)
	visit = func(t string, seen map[string]bool) {
		for p := range h.direct[t] {
			if seen[p] {
				continue
			}
			seen[p] = true
			acc[p] = true
			visit(p, seen)
		}
	}
	visit(name, map[string]bool{name: true})
	h.closure[name] = acc
}

// nearestPHPMethod walks up the hierarchy from start (breadth-first, nearest
// first) to the first ancestor type declaring method name, returning that
// method node. Used by the parent::/self:: scope bind.
func (r *Resolver) nearestPHPMethod(name string, start []string, direct map[string]map[string]bool, repo string) *graph.Node {
	r.phpPrepareTypes(start...)
	if r != nil && r.phpDispatchLazy != nil {
		direct = r.phpDispatchDirect
	}
	byRecv := map[string]*graph.Node{}
	for _, m := range r.cachedFindNodesByNameInRepo(name, repo) {
		if m == nil || m.Language != "php" || m.Kind != graph.KindMethod {
			continue
		}
		if graph.IsStub(m.ID) || graph.IsUnresolvedTarget(m.ID) {
			continue
		}
		if rc := nodeReceiverType(m); rc != "" {
			if _, ok := byRecv[rc]; !ok {
				byRecv[rc] = m
			}
		}
	}
	if len(byRecv) == 0 {
		return nil
	}
	visited := map[string]bool{}
	queue := append([]string{}, start...)
	for _, s := range start {
		visited[s] = true
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if m := byRecv[cur]; m != nil {
			return m
		}
		for p := range direct[cur] {
			if !visited[p] {
				visited[p] = true
				queue = append(queue, p)
			}
		}
	}
	return nil
}

// phpOverrideCandidates filters name-matched nodes to in-repo PHP method
// definitions, one per declaring type (deduped by receiver), excluding stubs
// and definitions with no declaring type.
func phpOverrideCandidates(raw []*graph.Node) []*graph.Node {
	var out []*graph.Node
	seen := map[string]bool{}
	for _, n := range raw {
		if n == nil || n.Language != "php" || n.Kind != graph.KindMethod {
			continue
		}
		if graph.IsStub(n.ID) || graph.IsUnresolvedTarget(n.ID) {
			continue
		}
		recv := nodeReceiverType(n)
		if recv == "" || seen[recv] {
			continue
		}
		seen[recv] = true
		out = append(out, n)
	}
	return out
}

// phpEnclosingClass returns the simple name of the class a caller node belongs
// to (its receiver / scope_class), or "" for a free function.
func phpEnclosingClass(caller *graph.Node) string {
	if caller == nil || caller.Meta == nil {
		return ""
	}
	if r, ok := caller.Meta["receiver"].(string); ok && r != "" {
		return phpBaseTypeName(r)
	}
	if r, ok := caller.Meta["scope_class"].(string); ok && r != "" {
		return phpBaseTypeName(r)
	}
	return ""
}

// phpEdgeExists reports whether a call edge from→to already exists (used to
// keep the fan-out idempotent across re-resolution).
func phpEdgeExists(g graph.Store, from, to string, line int, sameLine bool) bool {
	for _, e := range g.GetOutEdges(from) {
		if e != nil && e.To == to && e.Kind == graph.EdgeCalls && (!sameLine || e.Line == line) {
			return true
		}
	}
	return false
}

// phpEdgeTargetName resolves an edge target id to a simple type name, handling
// both an unresolved::<name> stub and a resolved node id.
func phpEdgeTargetName(g graph.Store, to string) string {
	if graph.IsUnresolvedTarget(to) {
		return graph.UnresolvedName(to)
	}
	if n := g.GetNode(to); n != nil {
		return n.Name
	}
	return graph.UnresolvedName(to)
}

// phpBaseTypeName reduces a possibly namespace-qualified PHP type reference to
// its simple name (`App\Service\User` → `User`, `\Foo` → `Foo`).
func phpBaseTypeName(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, `\`)
	if i := strings.LastIndexByte(s, '\\'); i >= 0 {
		s = s[i+1:]
	}
	return strings.TrimSpace(s)
}

// phpEdgeMetaString reads a string-valued edge meta key, "" when absent.
func phpEdgeMetaString(e *graph.Edge, key string) string {
	if e == nil || e.Meta == nil {
		return ""
	}
	if s, ok := e.Meta[key].(string); ok {
		return s
	}
	return ""
}

// phpEnsureMeta returns the edge's meta map, allocating it when nil.
func phpEnsureMeta(e *graph.Edge) map[string]any {
	if e.Meta == nil {
		e.Meta = map[string]any{}
	}
	return e.Meta
}

// phpTypedReceiverCaller reports whether a call came from PHP source, so the
// resolver knows a stated receiver_type should be honoured by the hierarchy
// walk instead of guessed at by directory adjacency. Scoped to PHP because the
// locality fallback is correct for languages whose directory is a real package
// boundary; PHP's is not.
func phpTypedReceiverCaller(caller *graph.Node) bool {
	return caller != nil && caller.Language == "php"
}

// phpNarrowByTargetFQN filters same-named type candidates down to the ones
// declared under the namespace the reference actually names. The PHP extractor
// stamps target_fqn by resolving the written name through the file's `use`
// imports and its own namespace, which is precisely PHP's own class-name
// resolution rule.
//
// Returns nil when the edge carries no fully-qualified target, when the
// target_fqn is not PHP-shaped (the C# extractor stamps the same key with
// dotted namespaces — see csharpNarrowByNamespace), or when no candidate
// matches — callers treat nil as "keep the candidates you had", so a
// reference into a vendor namespace the graph does not hold degrades to
// the previous ranking instead of losing its edge.
func phpNarrowByTargetFQN(e *graph.Edge, candidates []*graph.Node) []*graph.Node {
	fqn := phpEdgeMetaString(e, "target_fqn")
	if fqn == "" || len(candidates) < 2 {
		return nil
	}
	// A dotted qualifier without a backslash is a C# spelling, never PHP —
	// without this gate it would read as namespace "" and narrow onto a
	// global-namespace PHP class of the same name.
	if strings.Contains(fqn, ".") && !strings.Contains(fqn, `\`) {
		return nil
	}
	ns := ""
	if i := strings.LastIndex(fqn, `\`); i >= 0 {
		ns = fqn[:i]
	}
	var out []*graph.Node
	for _, c := range candidates {
		if c != nil && c.Language == "php" && phpNodeNamespace(c) == ns {
			out = append(out, c)
		}
	}
	return out
}

// phpAliasTypeCandidates handles a PHP type written under a use alias. Unlike
// ordinary namespace narrowing, an alias must never fall back to its written
// name: that name can belong to an unrelated class. The bool keeps a missing
// external target distinct from a reference that is not aliased.
func (r *Resolver) phpAliasTypeCandidates(e *graph.Edge, name, repo string) ([]*graph.Node, bool) {
	fqn := phpEdgeMetaString(e, "target_fqn")
	if fqn == "" || (strings.Contains(fqn, ".") && !strings.Contains(fqn, `\`)) {
		return nil, false
	}
	short := fqn
	if i := strings.LastIndex(fqn, `\`); i >= 0 {
		short = fqn[i+1:]
	}
	if short == name {
		return nil, false
	}
	var out []*graph.Node
	for _, c := range r.phpFindByFQN(fqn, repo) {
		if c.Kind == graph.KindType || c.Kind == graph.KindInterface {
			out = append(out, c)
		}
	}
	return out, true
}

// phpFindByFQN returns the PHP declarations whose namespace and name match a
// fully-qualified name. Used where a lookup by Node.QualName would be natural
// but is not available: qual_name backs a UNIQUE index that a duplicate FQN
// fails outright, so PHP carries its namespace in Meta instead.
func (r *Resolver) phpFindByFQN(fqn, repo string) []*graph.Node {
	name, ns := fqn, ""
	if i := strings.LastIndex(fqn, `\`); i >= 0 {
		ns, name = fqn[:i], fqn[i+1:]
	}
	if name == "" {
		return nil
	}
	var out []*graph.Node
	for _, c := range r.cachedFindNodesByNameInRepo(name, repo) {
		if c == nil || c.Language != "php" {
			continue
		}
		switch c.Kind {
		case graph.KindType, graph.KindInterface, graph.KindFunction:
		default:
			continue
		}
		if phpNodeNamespace(c) == ns {
			out = append(out, c)
		}
	}
	return out
}

type ancestorTier struct {
	kind string // class, trait, parent, or interface
	ids  []string
}

func (r *Resolver) phpAncestorID(e *graph.Edge, repo string) string {
	targets := r.phpFindByFQN(phpEdgeMetaString(e, "target_fqn"), repo)
	if len(targets) != 1 || (targets[0].Kind != graph.KindType && targets[0].Kind != graph.KindInterface) {
		return ""
	}
	return targets[0].ID
}

// phpParentID returns the unique direct class parent, skipping traits and interfaces.
func (r *Resolver) phpParentID(classID string) (string, bool) {
	class := r.cachedGetNode(classID)
	if class == nil || class.Language != "php" || class.Kind != graph.KindType {
		return "", false
	}
	var parents []string
	for _, e := range r.graph.GetOutEdges(classID) {
		if e.Kind == graph.EdgeExtends && phpEdgeMetaString(e, "via") != "trait" {
			parents = append(parents, r.phpAncestorID(e, class.RepoPrefix))
		}
	}
	if len(parents) != 1 || parents[0] == "" {
		return "", false
	}
	return parents[0], true
}

// phpAncestorChain returns typed precedence tiers; unknown ancestors leave a valid prefix and complete=false.
func (r *Resolver) phpAncestorChain(classID string) (chain []ancestorTier, complete bool) {
	return r.phpReceiverAncestorChain(classID, false)
}

func (r *Resolver) phpReceiverAncestorChain(classID string, partialTraits bool) (chain []ancestorTier, complete bool) {
	start := r.cachedGetNode(classID)
	if start == nil || start.Language != "php" {
		return nil, false
	}
	complete = true
	seen := map[string]bool{classID: true}
	pending := []ancestorTier{{"class", []string{classID}}}
	if start.Kind == graph.KindInterface {
		pending[0].kind = "interface"
	}
	var interfaces []string
	for len(pending) > 0 {
		level := pending[0]
		pending = pending[1:]
		chain = append(chain, level)
		next := []ancestorTier{{kind: "trait"}, {kind: "parent"}}
		traitsComplete := true
		for _, owner := range level.ids {
			for _, e := range r.graph.GetOutEdges(owner) {
				if e.Kind != graph.EdgeExtends && e.Kind != graph.EdgeImplements {
					continue
				}
				isTrait := phpEdgeMetaString(e, "via") == "trait"
				isInterface := e.Kind == graph.EdgeImplements || level.kind == "interface"
				id := r.phpAncestorID(e, start.RepoPrefix)
				if id == "" {
					complete = false
					traitsComplete = traitsComplete && !isTrait
					continue
				}
				if seen[id] {
					continue
				}
				seen[id] = true
				switch {
				case isTrait:
					next[0].ids = append(next[0].ids, id)
				case isInterface:
					interfaces = append(interfaces, id)
				default:
					next[1].ids = append(next[1].ids, id)
				}
			}
		}
		// An unknown trait can conflict with its siblings or override a parent.
		if !traitsComplete {
			if !partialTraits {
				return chain, false
			}
			// Preserve the legacy lookup through known traits in partial graphs.
			// Unknown traits still block lower-priority parents and interfaces;
			// every retained declaration must match its source FQN.
			pending = nil
			interfaces = nil
			next[1].ids = nil
		}
		for i := len(next) - 1; i >= 0; i-- {
			if len(next[i].ids) > 0 {
				pending = append([]ancestorTier{next[i]}, pending...)
			}
		}
		if len(pending) == 0 && len(interfaces) > 0 {
			if !complete {
				return chain, false
			}
			pending = []ancestorTier{{"interface", interfaces}}
			interfaces = nil
		}
	}
	return chain, complete
}

// phpReceiverMethod walks declaration identities rather than short receiver
// names, which may refer to unrelated classes in different namespaces.
func (r *Resolver) phpReceiverMethod(e *graph.Edge, name string) *graph.Node {
	repo := r.callerRepoPrefix(e)
	start := r.phpFindByFQN(phpEdgeMetaString(e, "receiver_fqn"), repo)
	if len(start) != 1 || (start[0].Kind != graph.KindType && start[0].Kind != graph.KindInterface) {
		return nil
	}
	methods := r.cachedFindNodesByNameInRepo(name, repo)
	chain, complete := r.phpAncestorChain(start[0].ID)
	if !complete {
		chain, _ = r.phpReceiverAncestorChain(start[0].ID, true)
	}
	for _, level := range chain {
		var pick *graph.Node
		for _, id := range level.ids {
			typ := r.cachedGetNode(id)
			for _, m := range methods {
				if m.Language == "php" && m.Kind == graph.KindMethod &&
					m.FilePath == typ.FilePath && nodeReceiverType(m) == typ.Name &&
					phpNodeNamespace(m) == phpNodeNamespace(typ) {
					if pick != nil && pick.ID != m.ID {
						return nil
					}
					pick = m
				}
			}
		}
		if pick != nil {
			return pick
		}
	}
	return nil
}

// phpNodeNamespace reads the namespace a PHP declaration lives in.
func phpNodeNamespace(n *graph.Node) string {
	if n == nil || n.Meta == nil {
		return ""
	}
	s, _ := n.Meta[MetaScopeNamespace].(string)
	return s
}
