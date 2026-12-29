package resolver

import (
	"maps"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// Declarations are shared between mounts; the results of following a use
// (particularly crate:: and super::) are not.
type rustMountSource struct {
	items   map[string]*graph.Node
	imports map[string]rustAliasEntry
	exports map[string]bool
	// Simple globs kept as a list: a name from exactly one glob is
	// decidable, from several it is not. Non-simple wildcard blocks.
	globs       []string
	globPub     map[string]bool // glob prefixes from pub use: visible cross-crate
	globBlocked bool
}

func (idx *rustMountIndex) source(site rustMountSite) *rustMountSource {
	if src := idx.sources[site]; src != nil {
		return src
	}
	src := &rustMountSource{items: make(map[string]*graph.Node)}
	idx.sources[site] = src
	nodes, loaded := idx.nodes[site.file]
	if !loaded {
		nodes = idx.g.GetFileNodes(site.file)
	}
	for _, n := range nodes {
		if n.Language != "rust" || rustNodeSite(n) != site {
			continue
		}
		switch n.Kind {
		case graph.KindFunction:
			if site.scope == "" && n.Meta["rust_root_function"] != true {
				continue
			}
		case graph.KindType, graph.KindInterface:
		default:
			continue
		}
		if _, conflict := src.items[n.Name]; conflict {
			src.items[n.Name] = nil
		} else {
			src.items[n.Name] = n
		}
	}
	if site.scope != "" {
		return src // never apply a file-root import to a nested inline scope
	}
	imports, loaded := idx.imports[site.file]
	if !loaded {
		imports = idx.g.GetOutEdges(site.file)
	}
	for _, e := range imports {
		if e.Kind != graph.EdgeImports || e.Meta["rust_use_non_root"] == true {
			continue
		}
		raw, _ := e.Meta["rust_source_use_path"].(string)
		if strings.Contains(raw, "*") {
			if prefix, ok := strings.CutSuffix(raw, "::*"); ok && prefix != "" && !strings.ContainsAny(prefix, "{},*") {
				seen := false
				for _, g := range src.globs {
					seen = seen || g == prefix
				}
				if !seen {
					src.globs = append(src.globs, prefix)
				}
				if e.Meta["reexport"] == true {
					if src.globPub == nil {
						src.globPub = make(map[string]bool)
					}
					src.globPub[prefix] = true
				}
			} else {
				src.globBlocked = true // non-simple wildcard
			}
		}
		if src.imports == nil {
			src.imports = make(map[string]rustAliasEntry)
			src.exports = make(map[string]bool)
		}
		for _, binding := range parseRustUseBindings(raw) {
			addRustAlias(src.imports, binding.local, rustAliasEntry{source: binding.source})
			src.exports[binding.local] = e.Meta["reexport"] == true
		}
	}
	return src
}

// rustMountPlace is what a path leads to: a module, or an item declared in one.
type rustMountPlace struct {
	asker  *rustTestModule // whose view decides what is visible further on
	module *rustTestModule
	item   *graph.Node
	// The path crossed into another crate through a re-export, so what it
	// ends at has to be public.
	public bool
}

// The bool is "proven": this context was fully understood, so absence
// can refuse other edges. False is "unknown here" (unattributed use,
// competing decl, unexpandable wildcard, depth limit), never "absent".
func (idx *rustMountIndex) lookup(caller, m *rustTestModule, p string) (*graph.Node, bool) {
	// An answer from inside a circle of globs can lack what the rest of the
	// circle adds, so it is good for one search only. typeMethod starts a
	// search of its own inside another one.
	outer := idx.globAnswers
	idx.globAnswers = nil
	defer func() { idx.globAnswers = outer }()
	places, known := idx.search(caller, m, p, 0)
	if len(places) == 0 {
		return nil, known
	}
	return places[0].item, known
}

// search follows a path from m. A path that ends in "::" asks for the module or
// type itself and can have several answers, any other one asks for an item.
func (idx *rustMountIndex) search(asker, m *rustTestModule, p string, depth int) ([]rustMountPlace, bool) {
	if m == nil || depth >= rustAliasDepthLimit {
		return nil, false
	}
	if p == "" {
		return []rustMountPlace{{asker: asker, module: m}}, true
	}
	head, tail, qualified := strings.Cut(p, "::")
	if unit, ok := strings.CutSuffix(head, "#unit"); ok {
		decl, known := idx.search(asker, m, unit, depth+1)
		if len(decl) == 0 || decl[0].item == nil || decl[0].item.Meta["rust_unit_struct"] != true {
			return nil, known
		}
		head = unit
	}
	switch head {
	case "crate":
		return idx.search(asker, m.root, tail, depth+1)
	case "self":
		return idx.search(asker, m, tail, depth+1)
	case "super":
		return idx.search(asker, m.parent, tail, depth+1)
	}
	if m.lazyDir != "" {
		idx.expand(m, m.lazyDir, true)
		m.lazyDir = ""
	}
	// A path that ends here means an item. `mod timeout; pub use timeout::timeout;`
	// has a module of the same name, and that one is not what is called.
	if decl, declared := idx.decls[m.rustMountSite][head]; declared && qualified {
		if idx.isAmbiguous(m.rustMountSite, head) || decl == nil || decl.Meta["rust_mount_blocked"] == true {
			return nil, false // present but not understood in this context
		}
		if rustDeclCfgExcluded(decl, m.root) {
			return nil, true // compiled out in this context
		}
		if !m.visible(asker, decl) {
			return nil, true
		}
		child := m.children[head]
		if child == nil {
			return nil, false // file missing/cyclic in this mount: undecidable
		}
		return idx.search(asker, child, tail, depth+1)
	}
	src := idx.source(m.rustMountSite)
	if item, found := src.items[head]; found {
		if item == nil {
			return nil, false // conflicting items share this name here
		}
		if !m.visible(asker, item) {
			return nil, true
		}
		place := rustMountPlace{asker: asker, module: m, item: item}
		if !qualified {
			return []rustMountPlace{place}, true
		}
		return idx.members(place, tail)
	}
	if binding, found := src.imports[head]; found {
		if binding.ambiguous {
			return nil, false
		}
		if asker.root != m.root && !src.exports[head] {
			return nil, true
		}
		next := joinRustUsePath(binding.source, tail)
		if strings.HasSuffix(p, "::") {
			next += "::"
		}
		// A re-export can name a public item inside a private module.
		places, known := idx.search(m, m, next, depth+1)
		if asker.root != m.root {
			return publicRustMountPlaces(places, known, p)
		}
		return places, known
	}
	if head != "" && head == m.root.libName {
		return idx.search(asker, m.root.library, tail, depth+1)
	}
	if len(src.globs) != 0 || src.globBlocked {
		return idx.searchGlobs(asker.root != m.root, m, p, depth)
	}
	return nil, false
}

// members follows the rest of a path into a type.
func (idx *rustMountIndex) members(place rustMountPlace, tail string) ([]rustMountPlace, bool) {
	if place.item.Kind != graph.KindType || strings.HasSuffix(tail, "::") {
		return nil, true
	}
	if tail == "" {
		return []rustMountPlace{place}, true
	}
	var method *graph.Node
	for step := range strings.SplitSeq(tail, ".") {
		if method != nil && (method.Meta["rust_returns_self"] != true || method.Meta["is_async"] == true) {
			return nil, true
		}
		cand, state := idx.typeMethod(place.item, step, place.module)
		if state == rustMethodUnknown {
			return nil, false
		}
		if cand == nil || !place.module.visible(place.asker, cand) {
			return nil, true
		}
		method = cand
	}
	place.item = method
	return []rustMountPlace{place}, true
}

// publicRustMountPlaces drops the items that another crate can't see. Of a
// module or type it only notes that what the path ends at has to be public.
func publicRustMountPlaces(places []rustMountPlace, known bool, p string) ([]rustMountPlace, bool) {
	var kept []rustMountPlace
	for _, place := range places {
		if strings.HasSuffix(p, "::") {
			place.public = true
		} else if place.item != nil && place.item.Meta["visibility"] != "public" {
			continue
		}
		kept = append(kept, place)
	}
	return kept, known || len(kept) < len(places)
}

// rustGlobPath is a path that is looked for behind the globs of a module.
type rustGlobPath struct {
	m       *rustTestModule
	path    string
	foreign bool // asked from another crate
}

type rustGlobAnswer struct {
	places []rustMountPlace
	known  bool
}

// searchGlobs looks for p behind the globs of m. Modules that glob-import each
// other form circles, and many routes lead to the same module. One search asks
// each module only once: a module that is still being asked counts as unknown,
// and in a round it answers with what it gave in the rounds before.
func (idx *rustMountIndex) searchGlobs(foreign bool, m *rustTestModule, p string, depth int) ([]rustMountPlace, bool) {
	answers, round := &idx.globAnswers, idx.globRound
	if round != nil {
		answers = &round.answers
	}
	key := rustGlobPath{m: m, path: p, foreign: foreign}
	if answer, asked := (*answers)[key]; asked {
		return answer.places, answer.known
	}
	if *answers == nil {
		*answers = make(map[rustGlobPath]rustGlobAnswer)
	}
	if round != nil {
		(*answers)[key] = rustGlobAnswer{places: round.before[key]}
	} else {
		(*answers)[key] = rustGlobAnswer{}
	}
	places, known := idx.askGlobs(foreign, m, p, depth)
	if round != nil && len(places) > len(round.before[key]) {
		round.before[key], round.grew = places, true
	}
	(*answers)[key] = rustGlobAnswer{places: places, known: known}
	return places, known
}

func (idx *rustMountIndex) askGlobs(foreign bool, m *rustTestModule, p string, depth int) ([]rustMountPlace, bool) {
	src := idx.source(m.rustMountSite)
	var found []rustMountPlace
	allKnown, eligible := !src.globBlocked, false
	for _, glob := range src.globs {
		if foreign && !src.globPub[glob] {
			continue // a private glob does not re-export across crates
		}
		eligible = true
		// The glob's module may be private while its pub use re-exports the
		// item. The item itself must be public when viewed from another crate.
		targets, known := idx.globTarget(m, glob)
		allKnown = allKnown && known
		for _, target := range targets {
			var places []rustMountPlace
			if target.item != nil {
				places, known = idx.members(target, p)
			} else {
				// The path stays as it is and each module is asked for it
				// once, so this needs no limit of its own.
				places, known = idx.search(target.asker, target.module, p, depth)
			}
			if target.public || foreign {
				places, known = publicRustMountPlaces(places, known, p)
			}
			allKnown = allKnown && known
			for _, place := range places {
				// `use super as up;` names a module, never an item.
				if (place.item != nil || strings.HasSuffix(p, "::")) && !slices.Contains(found, place) {
					found = append(found, place)
				}
			}
		}
	}
	if strings.HasSuffix(p, "::") {
		return found, eligible && allKnown
	}
	for _, place := range found {
		if place.item.ID != found[0].item.ID {
			return nil, false // several globs give the name
		}
	}
	if len(found) != 0 {
		return found[:1], true
	}
	return nil, eligible && allKnown
}

type rustGlob struct {
	m      *rustTestModule
	prefix string
}

// rustGlobRound is one round of following globs to their targets.
type rustGlobRound struct {
	answers map[rustGlobPath]rustGlobAnswer
	asked   map[rustGlob]bool
	before  map[rustGlobPath][]rustMountPlace // the most places of any round so far
	grew    bool                              // something was found that no round before had
}

// globTarget returns the modules and types that a glob of m names. The first
// name of its path can come from another glob (`use super::*; use shapes::*;`),
// also in a circle. So the targets are followed in rounds until none is added,
// and are final then. A glob on another library has none.
func (idx *rustMountIndex) globTarget(m *rustTestModule, prefix string) ([]rustMountPlace, bool) {
	glob := rustGlob{m: m, prefix: prefix}
	if target, final := idx.globTargets[glob]; final {
		return target.places, target.known
	}
	if idx.globRound != nil {
		return idx.followGlob(glob)
	}
	idx.globFound = make(map[rustGlob]rustGlobAnswer)
	before := make(map[rustGlobPath][]rustMountPlace)
	for grew := true; grew; grew = idx.globRound.grew {
		idx.globRound = &rustGlobRound{asked: make(map[rustGlob]bool), before: before}
		idx.followGlob(glob)
	}
	if idx.globTargets == nil {
		idx.globTargets = make(map[rustGlob]rustGlobAnswer)
	}
	maps.Copy(idx.globTargets, idx.globFound)
	idx.globRound, idx.globFound = nil, nil
	return idx.globTargets[glob].places, idx.globTargets[glob].known
}

// followGlob asks for the target of a glob once per round. While that is under
// way it answers with the targets of the round before.
func (idx *rustMountIndex) followGlob(glob rustGlob) ([]rustMountPlace, bool) {
	round, before := idx.globRound, idx.globFound[glob]
	if round.asked[glob] {
		return before.places, before.known
	}
	round.asked[glob] = true
	idx.globFound[glob] = rustGlobAnswer{places: before.places}
	places, known := idx.search(glob.m, glob.m, glob.prefix+"::", 0)
	if len(places) < len(before.places) {
		places = before.places // so the rounds always end
	}
	round.grew = round.grew || len(places) > len(before.places)
	idx.globFound[glob] = rustGlobAnswer{places: places, known: known}
	return places, known
}

type rustMethodState int

const (
	rustMethodFound rustMethodState = iota
	rustMethodMiss
	rustMethodUnknown
)

type rustMethodResult struct {
	node  *graph.Node
	state rustMethodState
}

// A method that could belong to the owner but lacks an exact import
// path is unknown, not evidence that an existing binding is wrong.
func (idx *rustMountIndex) typeMethod(owner *graph.Node, step string, ownerModule *rustTestModule) (*graph.Node, rustMethodState) {
	key := ownerModule.root.file + "\x00" + owner.ID + "\x00" + step
	if idx.methodCache == nil {
		idx.methodCache = make(map[string]rustMethodResult)
	} else if result, ok := idx.methodCache[key]; ok {
		return result.node, result.state
	}
	// A cyclic import can lead back through the same associated name.
	idx.methodCache[key] = rustMethodResult{state: rustMethodUnknown}
	var match *graph.Node
	ambiguous := false
	consider := func(method *graph.Node) {
		if method == nil || method.Kind != graph.KindMethod || method.Name != step || method.Language != "rust" {
			return
		}
		if match != nil && match.ID != method.ID {
			ambiguous = true
			return
		}
		match = method
	}
	var memberIDs []string
	for _, e := range graph.InEdgesByNodeIDsOfKinds(idx.g, []string{owner.ID}, []graph.EdgeKind{graph.EdgeMemberOf})[owner.ID] {
		if e != nil {
			memberIDs = append(memberIDs, e.From)
		}
	}
	members := idx.g.GetNodesByIDs(memberIDs)
	for _, n := range members {
		consider(n)
	}
	if match == nil && !ambiguous {
		plausible := false
		var defaults []*graph.Node
		for _, n := range idx.g.FindNodesByNameInRepo(step, owner.RepoPrefix) {
			if n == nil || n.Kind != graph.KindMethod || n.Language != "rust" {
				continue
			}
			receiver, _ := n.Meta["receiver"].(string)
			if n.Meta["trait_decl"] == "true" {
				if n.Meta["rust_trait_has_default"] == true {
					defaults = append(defaults, n)
				}
				continue
			}
			if rustCrateOf(n.FilePath) != rustCrateOf(owner.FilePath) {
				continue
			}
			if receiver != owner.Name && !strings.HasPrefix(receiver, owner.Name+"<") &&
				!strings.HasSuffix(receiver, "::"+owner.Name) {
				continue
			}
			if rustNodeSite(n) == rustNodeSite(owner) {
				consider(n)
				continue
			}
			// Resolve the impl's import with the normal module lookup. In
			// particular a re-export need not end in the declaring file's name.
			site := rustNodeSite(n)
			binding, ok := idx.source(site).imports[owner.Name]
			if !ok || binding.ambiguous {
				plausible = true
				continue
			}
			from := ownerModule.root
			if strings.HasPrefix(binding.source, "super::") || strings.HasPrefix(binding.source, "self::") {
				modules := idx.libraryModules(from, site)
				if len(modules) != 1 {
					plausible = true
					continue
				}
				from = modules[0]
			}
			resolved, known := idx.lookup(from, from, binding.source)
			if !known {
				plausible = true
			} else if resolved != nil && resolved.ID == owner.ID {
				consider(n)
			}
		}
		// A concrete impl takes precedence over every trait default.
		if match == nil && !ambiguous && len(defaults) != 0 {
			traits := idx.g.GetOutEdges(owner.ID)
			for _, candidate := range defaults {
				name := nodeReceiverType(candidate)
				id := candidate.FilePath + "::" + name
				direct := false
				for _, edge := range traits {
					if edge.Kind == graph.EdgeImplements {
						direct = direct || edge.To == id
						plausible = plausible || graph.UnresolvedName(edge.To) == name
					}
				}
				if direct {
					consider(candidate)
					continue
				}
				owners := idx.traitImplsFor(ownerModule.root, id)
				if owners[owner.ID] {
					consider(candidate)
				} else if owners[owner.Name] {
					plausible = true
				}
			}
		}
		ambiguous = ambiguous || match == nil && plausible
	}
	result := rustMethodResult{state: rustMethodMiss}
	switch {
	case ambiguous:
		result.state = rustMethodUnknown
	case match != nil:
		result.node, result.state = match, rustMethodFound
	}
	idx.methodCache[key] = result
	return result.node, result.state
}

// Empty split impls have no owner node in their source file. Resolve
// their file-owned inheritance references once per trait and crate root.
// A bare name in the result marks inconclusive evidence, never a match.
func (idx *rustMountIndex) traitImplsFor(root *rustTestModule, id string) map[string]bool {
	key := root.file + "\x00" + id
	if known, ok := idx.traitImpls[key]; ok {
		return known
	}
	owners := make(map[string]bool)
	idx.traitImpls[key] = owners
	trait := idx.g.GetNode(id)
	if trait == nil || trait.Kind != graph.KindInterface {
		return owners
	}
	ids := append(graph.UnresolvedNameCandidateIDs(trait), id)
	for _, edges := range graph.InEdgesByNodeIDsOfKinds(idx.g, ids, []graph.EdgeKind{graph.EdgeReferences}) {
		for _, e := range edges {
			paths, _ := e.Meta["rust_impl_owner"].(string)
			if paths == "" || rustCrateOf(e.FilePath) != rustCrateOf(root.file) {
				continue
			}
			traitPath, _ := e.Meta["rust_impl_trait"].(string)
			modules := idx.libraryModules(root, rustMountSite{file: e.FilePath})
			for _, m := range modules {
				decl, known := idx.lookup(m, m, traitPath)
				if known && (decl == nil || decl.ID != id) {
					continue
				}
				for path := range strings.SplitSeq(paths, "\n") {
					owner, resolved := idx.lookup(m, m, path)
					if !known || !resolved || len(modules) != 1 {
						owners[rustUseBindingName(path)] = true
					} else if owner != nil && owner.Kind == graph.KindType {
						owners[owner.ID] = true
					}
				}
			}
		}
	}
	return owners
}

func (m *rustTestModule) visible(caller *rustTestModule, item *graph.Node) bool {
	if item.Meta["visibility"] == "public" {
		return true
	}
	if m.root != caller.root {
		return false
	}
	if item.Meta["visibility"] == "internal" {
		return true
	}
	for ; caller != nil; caller = caller.parent {
		if caller == m {
			return true
		}
	}
	return false
}
