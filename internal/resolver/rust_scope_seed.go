package resolver

import (
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

// What the Rust scope pass reads after a save, by part:
//
//   - module imports (resolveRustModuleImports): the module files a changed
//     file's crate::, self:: and super:: imports can name, read by ID;
//   - use aliases and re-exports (rustTypeAliasIndex): the changed files'
//     imports, the imports elsewhere that lead into them and the
//     imports in the files declaring the selected receiver fields or
//     re-exporting directly imported crate-root names;
//   - traits (rustTraitTargetIndex): every trait with a name that a supertrait,
//     an override, a bound, an import, a receiver or a path in the changed
//     files uses, and every trait that declares a called method;
//   - supertrait edges (inheritRustTraitMethods): those out of the changed
//     files, and those elsewhere that lead into them;
//   - calls and overrides (rustScopeIndex): every method and function with a
//     called or overridden name, and every field with a name on a self.a.b
//     receiver;
//   - parameters: the changed files' own;
//   - implementations for Arc (rustArcImplTraits): the repository's files, when
//     a method called through a changed file's wrapper field is also declared
//     by a trait elsewhere.
//
// The asserted-field, asserted-Arc and enum-variant parts look everything up
// by ID or name themselves.
//
// The pass takes a single candidate for proof, so a name has to be read with
// every declaration that carries it. None of these reads has a row limit.
var rustScopeSeedDeclaration = frameworkSeedDeclaration{
	incoming:  []graph.EdgeKind{graph.EdgeImports, graph.EdgeExtends},
	readNodes: rustScopeSeedNodes,
	languages: []string{"rust"},
}

// rustScopeUnreadKinds are the common kinds the pass never looks up by name.
var rustScopeUnreadKinds = []graph.NodeKind{
	graph.KindParam, graph.KindVariable, graph.KindConstant, graph.KindType,
	graph.KindGenericParam, graph.KindPackage, graph.KindMacro, graph.KindLocal,
	graph.KindClosure, graph.KindEnumMember, graph.KindFile, graph.KindImport,
}

type rustFieldOwner struct{ repo, owner, field string }

// rustScopeSeedNames collects what the changed files name.
type rustScopeSeedNames struct {
	names   map[string]struct{}
	fileIDs map[string]struct{}
	// wrapped holds the methods called on a field of a wrapper type.
	wrapped map[string]struct{}
	// steps holds the names in receivers, after the first: only these can be fields.
	steps map[string]struct{}
}

func (s *rustScopeSeedNames) add(names ...string) {
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" && name != "*" && name != "self" && name != "Self" {
			s.names[name] = struct{}{}
		}
	}
}

// addPath adds the last name of a type or trait path.
func (s *rustScopeSeedNames) addPath(raw string) {
	s.add(rustUseBindingName(rustTraitPathHead(rustBaseTypeName(raw))))
}

func (s *rustScopeSeedNames) step(name string) {
	if s.steps != nil {
		s.steps[name] = struct{}{}
	}
}

// call adds the names resolve, resolveReceiverChain and
// borrowedFieldTraitMethod look one open call up by.
func (s *rustScopeSeedNames) call(e *graph.Edge) {
	s.add(selectorCallName(e.To))
	if receiver, _ := e.Meta["receiver_type"].(string); receiver != "" {
		s.addPath(receiver)
	}
	addCallPath := func(raw string) {
		segments := strings.Split(raw, "::")
		s.add(segments[len(segments)-1])
		if len(segments) > 1 {
			s.add(segments[len(segments)-2])
		}
	}
	if raw, _ := e.Meta["rust_path"].(string); raw != "" {
		addCallPath(raw)
	}
	if raw, _ := e.Meta["rust_async_recv_expr"].(string); raw != "" {
		if desc, ok := parseRustAsyncChainDesc(raw); ok {
			s.add(desc.baseMethod)
			s.addPath(desc.owner)
			for _, hop := range desc.hops {
				s.add(hop.name)
				s.step(hop.name)
			}
		}
	}
	expr, _ := e.Meta["rust_recv_expr"].(string)
	if expr == "" {
		return
	}
	steps := strings.Split(expr, ".")
	first := strings.TrimSuffix(steps[0], "?")
	if root, _ := e.Meta["rust_chain_root"].(string); root != "" {
		s.addPath(root)
	} else if fn, ok := strings.CutSuffix(first, "()"); ok {
		s.add(rustUseBindingName(fn))
	} else if strings.Contains(first, "::") {
		addCallPath(first)
	}
	// The wrapper and variant markers aren't part of the declaration name.
	for _, step := range steps[1:] {
		name, _, _ := strings.Cut(step, "#field")
		name = strings.TrimSuffix(name, "?")
		s.add(name)
		s.step(name)
	}
}

// use adds the names an import leads to, and the files its path can name.
func (s *rustScopeSeedNames) use(e *graph.Edge) {
	source, _ := e.Meta["rust_source_use_path"].(string)
	for _, raw := range []string{rustUsePathFromEdge(e), source} {
		if raw == "" {
			continue
		}
		for _, binding := range parseRustUseBindings(raw) {
			s.add(rustUseBindingName(binding.source))
		}
	}
	raw, open := strings.CutPrefix(e.To, "unresolved::import::")
	if !open {
		return
	}
	for _, id := range rustUseFileCandidates(e.From, strings.Split(raw, "/")) {
		s.fileIDs[id] = struct{}{}
	}
}

// bounds adds the traits a declaration's type parameters are bound by.
func (s *rustScopeSeedNames) bounds(params any) {
	entry := func(name string) {
		for _, bound := range rustTypeParamTraitNames(params, name) {
			s.addPath(bound)
		}
	}
	switch entries := params.(type) {
	case []map[string]string:
		for _, e := range entries {
			entry(e["name"])
		}
	case []any:
		for _, raw := range entries {
			switch e := raw.(type) {
			case map[string]any:
				name, _ := e["name"].(string)
				entry(name)
			case map[string]string:
				entry(e["name"])
			}
		}
	case map[string]string:
		for name := range entries {
			entry(name)
		}
	case map[string]any:
		for name := range entries {
			entry(name)
		}
	}
}

// rustScopeSeedNodes reads the declarations elsewhere that the pass looks up
// for the changed files.
func rustScopeSeedNodes(d *frameworkDeclaredSeed) []*graph.Node {
	if d.store == nil || len(d.fileIDs) == 0 {
		return nil
	}
	incoming := d.incomingOf(graph.EdgeImports)
	started := time.Now()
	defer func() { d.elapsed += time.Since(started) }()

	seed := rustScopeSeedNames{
		names: map[string]struct{}{}, fileIDs: map[string]struct{}{}, wrapped: map[string]struct{}{},
		steps: map[string]struct{}{},
	}
	repos := map[string]struct{}{}
	ownFields := map[rustFieldOwner]struct{}{}
	wrappers := map[string]struct{}{}
	for _, id := range d.fileIDs {
		n := d.fileNodes[id]
		if n.Language != "rust" {
			continue
		}
		repos[n.RepoPrefix] = struct{}{}
		switch n.Kind {
		case graph.KindFunction, graph.KindMethod:
			seed.bounds(n.Meta["type_params"])
		case graph.KindField:
			ownFields[rustFieldOwnerOf(n)] = struct{}{}
			if raw, _ := n.Meta["field_type"].(string); strings.Contains(raw, "<") {
				wrappers[n.Name] = struct{}{}
			}
		}
	}
	for row := range graph.EdgesInScopeSeq(d.store, d.scope.repoPrefixes, d.scope.filePaths,
		graph.EdgeCalls, graph.EdgeImports, graph.EdgeExtends, graph.EdgeOverrides) {
		e := row.Edge
		if e == nil {
			continue
		}
		d.rows++
		switch e.Kind {
		case graph.EdgeCalls:
			if !graph.IsUnresolvedTarget(e.To) || !rustScopeEdgeCandidate(e) {
				continue
			}
			seed.call(e)
			if expr, _ := e.Meta["rust_recv_expr"].(string); expr != "" {
				if _, ok := wrappers[strings.TrimPrefix(expr, "self.")]; ok {
					seed.wrapped[selectorCallName(e.To)] = struct{}{}
				}
			}
		case graph.EdgeImports:
			if strings.HasSuffix(e.From, ".rs") {
				seed.use(e)
			}
		case graph.EdgeExtends:
			raw, _ := e.Meta["rust_trait_path"].(string)
			if raw == "" {
				raw = strings.TrimPrefix(e.To, "unresolved::extends::")
			}
			seed.addPath(raw)
		case graph.EdgeOverrides:
			if !graph.IsUnresolvedTarget(e.To) {
				continue
			}
			if trait, method, ok := parseRustOverrideTarget(e.To); ok {
				seed.addPath(trait)
				seed.add(method)
			}
		}
	}
	for _, e := range incoming {
		if e.Meta["reexport"] == true && strings.HasSuffix(e.From, ".rs") {
			seed.use(e)
		}
	}

	var out []*graph.Node
	read := func(names map[string]struct{}, skip []graph.NodeKind) []*graph.Node {
		first := len(out)
		for _, repo := range sortedKeys(repos) {
			for _, nodes := range rustNodesByNames(d.store, sortedKeys(names), repo, skip) {
				out = append(out, nodes...)
			}
		}
		d.rows += len(out) - first
		return out[first:]
	}
	traits := map[string]struct{}{}
	competitor := false
	for _, n := range read(seed.names, rustScopeUnreadKinds) {
		if n.Meta["trait_decl"] != "true" {
			continue
		}
		if name := rustUseBindingName(rustBaseTypeName(nodeReceiverType(n))); name != "" {
			if _, known := seed.names[name]; !known {
				traits[name] = struct{}{}
			}
		}
		if _, called := seed.wrapped[n.Name]; called && d.fileNodes[n.ID] == nil {
			competitor = true
		}
	}
	// A method of a trait counts only with its trait at hand.
	read(traits, append([]graph.NodeKind{graph.KindMethod, graph.KindFunction, graph.KindField}, rustScopeUnreadKinds...))

	// A changed file's own field is the one its impl blocks mean: a field of
	// a type with the same name elsewhere must not take its place. A field that
	// no receiver goes through is not needed, and nor are its file's imports.
	out = slices.DeleteFunc(out, func(n *graph.Node) bool {
		if n.Kind != graph.KindField {
			return false
		}
		_, own := ownFields[rustFieldOwnerOf(n)]
		_, step := seed.steps[n.Name]
		return own || !step
	})
	if len(seed.fileIDs) > 0 {
		for _, n := range d.store.GetNodesByIDs(sortedKeys(seed.fileIDs)) {
			if n != nil && n.Kind == graph.KindFile {
				out = append(out, n)
				d.rows++
			}
		}
	}
	if competitor {
		for n := range graph.NodesInScopeSeq(d.store, sortedKeys(repos), nil, graph.KindFile) {
			d.rows++
			if raw, _ := n.Meta["rust_trait_impl_receivers"].(string); raw != "" {
				out = append(out, n)
			}
		}
	}
	return out
}

func rustFieldOwnerOf(n *graph.Node) rustFieldOwner {
	return rustFieldOwner{repo: n.RepoPrefix, owner: rustBaseTypeName(nodeReceiverType(n)), field: n.Name}
}

// rustNodesByNames reads every Rust node of one repository with one of names,
// without the kinds in skip.
func rustNodesByNames(store graph.Store, names []string, repo string, skip []graph.NodeKind) map[string][]*graph.Node {
	if len(names) == 0 {
		return nil
	}
	if finder, ok := store.(graph.RepoLanguageNamesExcludingKindsFinder); ok {
		return finder.FindNodesByNamesInRepoLanguagesExcludingKinds(names, repo, []string{"rust"}, skip)
	}
	// graph.FindNodesByNamesInRepoLanguages would read the whole repository here.
	out := store.FindNodesByNames(names)
	for name, nodes := range out {
		out[name] = slices.DeleteFunc(slices.Clone(nodes), func(n *graph.Node) bool {
			return n == nil || n.RepoPrefix != repo || n.Language != "rust" || slices.Contains(skip, n.Kind)
		})
	}
	return out
}

// rustUseFileCandidates lists the module files resolveRustUseFile looks for.
func rustUseFileCandidates(srcFile string, segs []string) []string {
	var ids []string
	resolveRustUseFile(srcFile, segs, func(id string) bool {
		ids = append(ids, id)
		return false
	})
	return ids
}

func sortedKeys(set map[string]struct{}) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
