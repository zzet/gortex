package resolver

import (
	"iter"
	"maps"
	"slices"
	"strings"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

// A Rust call with a path is bound by the Rust pass, which reads only the calls
// of the files a save changed. An incoming pass therefore decides the open ones
// that other files make of the names its files declare, or no longer declare. It
// never moves a call that is bound. One that had no link binds only to a declaration
// that the save adds, or to the one whose module its path names. If another one of the
// name has gone, that alone says nothing about which of the two the call means: it was
// open before because of that.
//
// It decides them by the rules of the Rust pass itself (rustScopeIndex.resolve),
// over the rows they read for these calls instead of the whole graph. The rules
// take a single candidate for proof, so what they read has to be complete:
//
//   - methods, functions and parameters: all of the calling repository that have
//     names seeded by these calls. Additional lookups use the backing store.
//   - traits: all of the repository, with what they extend, if one of those
//     methods is declared in a trait. Otherwise no trait has a method to offer.
//   - imports: all of the repository's Rust files. They name the foreign crates,
//     and an alias can lead through any file that re-exports the name.
//   - fields: names used in a receiver chain, as in the scoped Rust pass.
//
// A failed read decides nothing.

// openRustPathCall returns the path of an open Rust call and the name it calls.
// A call through a value has no path, and a macro is no function.
func openRustPathCall(e *graph.Edge) (path []string, name string) {
	if e == nil || e.Kind != graph.EdgeCalls || !graph.IsUnresolvedTarget(e.To) || e.Meta["rust_macro"] != nil ||
		e.Meta["rust_recv"] != nil || e.Meta["rust_recv_expr"] != nil || e.Meta["receiver_type"] != nil {
		return nil, ""
	}
	full, _ := e.Meta["rust_path"].(string)
	path = strings.Split(full, "::")
	if len(path) < 2 {
		return nil, ""
	}
	return path[:len(path)-1], path[len(path)-1]
}

// leadsTo reports whether the path of a call can lead to the target that the rules
// of idx have just found. They go by names, and a link stays: a new spawn would
// collect the thread::spawn of every unchanged file, and a type that is gone for a
// while would lose its calls to one of another crate. If modules are given, the path has
// to name the module of the target, written in one of them.
func (rows *rustCallRows) leadsTo(target *graph.Node, idx *rustScopeIndex, caller *graph.Node, path []string, name string, modules []string) bool {
	exactly := len(modules) > 0
	if path[0] == "Self" {
		path = strings.Split(rustBaseTypeName(nodeReceiverType(caller)), "::")
	}
	// Where the path begins says the line that imports its first part, at the root
	// of the file or else in one of its modules or functions.
	if idx.typeAliases != nil {
		file := rustAliasKey{repo: caller.RepoPrefix, file: caller.FilePath}
		root, imported := idx.typeAliases.rootUses[rustAliasKey{repo: file.repo, file: file.file, name: path[0]}]
		if imported && !root.ambiguous {
			path = append(strings.Split(root.source, "::"), path[1:]...)
			if _, file := rustTraitCrateAndModule(caller.FilePath); exactly {
				modules = []string{file}
			}
		} else {
			for _, use := range idx.typeAliases.uses[file] {
				if first, _, _ := strings.Cut(use.source, "::"); use.local == path[0] && (exactly || rustStandardCrate(first)) {
					return false
				}
			}
		}
	}
	if exactly && !slices.ContainsFunc(modules, func(from string) bool { return rows.pathNames(path, from, caller, target) }) {
		return false
	}
	if rustStandardCrate(path[0]) || rustCrateKeyword(path[0]) && rustAliasCrate(caller.FilePath) != rustAliasCrate(target.FilePath) {
		return false
	}
	module := path[len(path)-1]
	return idx.lastReason != "module_path" || rustCrateKeyword(module) || rustDeclaredIn(target, module) || rows.reexported(target, caller, module, name)
}

// pathNames reports whether path, written in the module from of the caller's crate, names
// the module of target, and its type if that is a method.
func (rows *rustCallRows) pathNames(path []string, from string, caller, target *graph.Node) bool {
	crate, module := rustFactoryModule(target)
	if owner := rustBaseTypeName(nodeReceiverType(target)); owner != "" {
		module = strings.TrimPrefix(module+"::"+owner, "::")
	}
	own, _ := rustFactoryModule(caller)
	if own != crate {
		return rustNamesCrate(path[0], crate, rows.libraries.member(rows.GetNode, target)) && strings.Join(path[1:], "::") == module
	}
	in := splitRustModulePath(from)
	for ; len(path) > 0 && rustCrateKeyword(path[0]); path = path[1:] {
		if path[0] == "crate" {
			in = nil
		} else if path[0] == "super" && len(in) > 0 {
			in = in[:len(in)-1]
		}
	}
	return strings.Join(append(slices.Clip(in), path...), "::") == module
}

// rustNamesCrate reports whether the first part of a path in another crate can be the crate
// in this folder. library is the name in its manifest. If that is not known, the folder has
// to be the name or the end of it: the crate in settings can be called myapp-settings.
func rustNamesCrate(part, crate, library string) bool {
	if library != "" {
		return part == library
	}
	folder := strings.ReplaceAll(crate[strings.LastIndex(crate, "/")+1:], "-", "_")
	return folder != "" && (part == folder || strings.HasSuffix(part, "_"+folder))
}

func rustStandardCrate(part string) bool {
	return part == "std" || part == "core" || part == "alloc"
}

func rustCrateKeyword(part string) bool {
	return part == "crate" || part == "self" || part == "super"
}

// rustDeclaredIn reports whether n is declared in a module of this name: in its
// file, in a folder, or in a module written inside the file.
func rustDeclaredIn(n *graph.Node, module string) bool {
	inline, _ := n.Meta["scope_mod"].(string)
	modules := strings.Split(strings.ReplaceAll(strings.TrimSuffix(n.FilePath, ".rs"), "-", "_"), "/")
	return slices.Contains(append(modules, strings.Split(inline, "::")...), module)
}

// reexported reports whether the file of a module in the caller's crate re-exports
// the function from where it is, by its name or along with everything there.
func (rows *rustCallRows) reexported(fn, caller *graph.Node, module, name string) bool {
	if rows.exports == nil {
		rows.exports = make(map[string][]*graph.Edge)
		for _, e := range rows.edges[graph.EdgeImports] {
			if e.Meta["reexport"] == true {
				_, file := rustTraitCrateAndModule(e.From)
				in := rustUseBindingName(file)
				rows.exports[in] = append(rows.exports[in], e)
			}
		}
	}
	for _, e := range rows.exports[module] {
		if rustAliasCrate(e.From) != rustAliasCrate(caller.FilePath) {
			continue
		}
		if rustReexports(e, fn, name, rows.libraries.member(rows.GetNode, fn)) {
			return true
		}
	}
	return false
}

// rustReexports reports whether the import e re-exports n from where it is.
func rustReexports(e *graph.Edge, n *graph.Node, name, library string) bool {
	return e.Meta["reexport"] == true && rustUseBrings(e, n, name, library)
}

// rustUseBrings reports whether the import e gives n its name in the root of a file. In
// the crate of n, its path has to begin there: a library can have a module of the same name.
// A binary calls its own library by the name in the manifest.
func rustUseBrings(e *graph.Edge, n *graph.Node, name, library string) bool {
	if e.Meta["rust_use_non_root"] == true {
		return false
	}
	begins := func(path string) bool {
		first, _, _ := strings.Cut(path, "::")
		return rustCrateKeyword(first) || rustDeclaredIn(n, first) || first != "" && first == library || !rustSameCrate(e.From, n.FilePath)
	}
	source, _ := e.Meta["rust_source_use_path"].(string)
	if from, all := strings.CutSuffix(source, "::*"); all && rustDeclaredIn(n, rustUseBindingName(from)) && begins(from) {
		return true
	}
	return slices.ContainsFunc(parseRustUseBindings(source), func(use rustUseBinding) bool {
		from, same := strings.CutSuffix(use.source, "::"+name)
		in := rustUseBindingName(from)
		return same && use.local == name && (rustCrateKeyword(in) || rustDeclaredIn(n, in)) && begins(from)
	})
}

// linkOpenRustPathCalls binds the open path calls among waiting which the rules
// can decide, and adds those to the batch that are not in it. A call of a
// repository that the pass is not about waits for what its own declares.
func (r *Resolver) linkOpenRustPathCalls(waiting []*graph.Edge, batch []graph.EdgeReindex, stats *ResolveStats) []graph.EdgeReindex {
	names := make(map[string]map[string]struct{}) // by repository
	calls := make(map[string][]*graph.Edge)
	for _, e := range waiting {
		if e == nil || e.Kind != graph.EdgeCalls || !graph.IsUnresolvedTarget(e.To) ||
			!strings.HasSuffix(e.FilePath, ".rs") || e.Meta["rust_macro"] != nil || graph.RestubConfined(e) {
			continue
		}
		_, name := openRustPathCall(e)
		if name == "" && !rustScopeEdgeCandidate(e) {
			continue
		}
		caller := r.cachedGetNode(e.From)
		if caller == nil || caller.Language != "rust" {
			continue
		}
		repo := caller.RepoPrefix
		if _, ours := r.incomingRepos[repo]; !ours && r.incomingRepos != nil {
			continue
		}
		if names[repo] == nil {
			names[repo] = make(map[string]struct{})
		}
		if name != "" {
			names[repo][name] = struct{}{}
		} else {
			seed := rustScopeSeedNames{names: names[repo]}
			seed.call(e)
		}
		calls[repo] = append(calls[repo], e)
	}
	if len(calls) == 0 {
		return batch
	}
	batched := make(map[*graph.Edge]struct{}, len(batch))
	for _, move := range batch {
		batched[move.Edge] = struct{}{}
	}
	for _, repo := range slices.Sorted(maps.Keys(calls)) {
		rows, err := readRustCallRows(r.graph, repo, slices.Sorted(maps.Keys(names[repo])))
		if err != nil {
			r.logger.Warn("resolver: open Rust calls not decided", zap.String("repo", repo), zap.Error(err))
			continue
		}
		idx, _ := buildRustScopeIndex(rows, nil)
		if idx == nil {
			continue
		}
		for _, e := range calls[repo] {
			caller := r.cachedGetNode(e.From)
			var to string
			if expr, chain := rustReceiverChain(e); chain {
				to = idx.resolveReceiverChain(rows, e, caller, expr)
			} else {
				to = idx.resolve(e, caller)
			}
			target := r.cachedGetNode(to)
			if target == nil {
				continue
			}
			if path, name := openRustPathCall(e); name != "" {
				var modules []string
				if graph.LastLink(e).ID == "" && !r.addedBySave(target) {
					modules = r.rustNamesFrom(caller)
				}
				if !rows.leadsTo(target, idx, caller, path, name, modules) {
					continue
				}
			} else if target.Kind != graph.KindMethod || !r.addedBySave(target) {
				// A missing method can reappear after its former caller was
				// re-parsed. Losing a homonym is not evidence for a new link.
				continue
			}
			move := graph.EdgeReindex{Edge: e, OldTo: e.To}
			e.To, e.Origin, e.Confidence = to, idx.lastOrigin, idx.lastConfidence
			e.ConfidenceLabel = graph.ConfidenceLabelFor(graph.EdgeCalls, idx.lastConfidence)
			e.Meta["rust_resolution"] = idx.lastReason
			stats.Resolved++
			stats.noteBound(e)
			if e.FilePath != "" {
				if stats.ReboundFiles == nil {
					stats.ReboundFiles = make(map[string]struct{})
				}
				stats.ReboundFiles[e.FilePath] = struct{}{}
			}
			if _, ok := batched[e]; !ok {
				batch = append(batch, move)
			}
		}
	}
	return batch
}

// addedBySave reports whether the file of n did not declare it before the save that
// the running pass follows. A start does not know, and takes all of a changed file.
func (r *Resolver) addedBySave(n *graph.Node) bool {
	before, known := r.priorDeclarations[n.FilePath]
	if !known {
		return len(r.priorDeclarations) == 0 && slices.Contains(r.incomingFiles, n.FilePath)
	}
	return !slices.ContainsFunc(graph.UnresolvedNameCandidateIDs(n), func(key string) bool { return before.declares(key, n.ID) })
}

// reposOf returns the repositories of the frontier's files.
func (f incrementalFileFrontier) reposOf() map[string]struct{} {
	repos := make(map[string]struct{})
	for _, path := range f.paths {
		for _, n := range f.nodesByFile[path] {
			if n != nil {
				repos[n.RepoPrefix] = struct{}{}
			}
		}
	}
	return repos
}

func rustDeclarations(store graph.Store, repo string, names []string) ([]*graph.Node, error) {
	found, err := graph.FindNodesByResolverNameScopes(store, []graph.ResolverNameScope{{RepoPrefix: repo, Languages: []string{"rust"}, Names: names}})
	if err != nil || len(found) == 0 {
		return nil, err
	}
	var out []*graph.Node
	for _, name := range names {
		out = append(out, found[0][name]...)
	}
	return out, nil
}

// rustCallRows is a store that lists, of the kinds which buildRustScopeIndex
// reads, only the rows that decide some calls of one repository. Lookups by ID go
// to the store behind it, and nothing is written.
type rustCallRows struct {
	graph.Store
	nodes   map[graph.NodeKind][]*graph.Node
	edges   map[graph.EdgeKind][]*graph.Edge
	exports map[string][]*graph.Edge // re-exports by the module of their file; filled when asked for

	libraries rustLibraryNames
}

func readRustCallRows(store graph.Store, repo string, names []string) (*rustCallRows, error) {
	rows := &rustCallRows{Store: store, nodes: make(map[graph.NodeKind][]*graph.Node), edges: make(map[graph.EdgeKind][]*graph.Edge), libraries: make(rustLibraryNames)}
	declared, err := rustDeclarations(store, repo, names)
	if err != nil {
		return nil, err
	}
	var inTraits []string
	for _, n := range declared {
		if n.Kind == graph.KindInterface {
			continue // read below, all or none
		}
		rows.nodes[n.Kind] = append(rows.nodes[n.Kind], n)
		if n.Kind == graph.KindMethod && n.Meta["trait_decl"] == "true" {
			inTraits = append(inTraits, n.ID)
		}
	}
	if len(rows.nodes[graph.KindMethod])+len(rows.nodes[graph.KindFunction]) == 0 {
		return rows, nil // nothing to call, whatever the imports say
	}
	files := graph.ReadRepoNodeIDsByKinds(store, []string{repo}, []graph.NodeKind{graph.KindFile})
	files = slices.DeleteFunc(files, func(id string) bool { return !strings.HasSuffix(id, ".rs") })
	rows.readOutEdges(files, graph.EdgeImports)
	if len(inTraits) > 0 {
		rows.readOutEdges(inTraits, graph.EdgeMemberOf)
		traits := graph.ReadRepoNodeIDsByKinds(store, []string{repo}, []graph.NodeKind{graph.KindInterface})
		byID := store.GetNodesByIDs(traits)
		for _, id := range traits {
			if n := byID[id]; n != nil {
				rows.nodes[graph.KindInterface] = append(rows.nodes[graph.KindInterface], n)
			}
		}
		rows.readOutEdges(traits, graph.EdgeExtends)
	}
	return rows, nil
}

// readOutEdges adds copies: the index binds open extends edges to use them, and
// the rows are not this pass's to change.
func (rows *rustCallRows) readOutEdges(from []string, kind graph.EdgeKind) {
	slices.Sort(from)
	byNode := graph.OutEdgesByNodeIDsOfKinds(rows.Store, from, []graph.EdgeKind{kind})
	for _, id := range from {
		for _, e := range byNode[id] {
			own := *e
			own.Meta = maps.Clone(e.Meta)
			rows.edges[kind] = append(rows.edges[kind], &own)
		}
	}
}

func (rows *rustCallRows) NodesByKind(kind graph.NodeKind) iter.Seq[*graph.Node] {
	return slices.Values(rows.nodes[kind])
}

func (rows *rustCallRows) EdgesByKind(kind graph.EdgeKind) iter.Seq[*graph.Edge] {
	return slices.Values(rows.edges[kind])
}

func (rows *rustCallRows) NodePlacementsByIDs(ids []string) map[string]graph.NodePlacement {
	return graph.NodePlacementsByIDs(rows.Store, ids)
}

func (rows *rustCallRows) ReindexEdges([]graph.EdgeReindex) {}
