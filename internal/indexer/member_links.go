package indexer

import (
	"context"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/resolver"
)

// A Go method's member_of link is recorded in the method's file and names a
// type that another file of the package may declare. The extractor sees one
// file, so it writes `<method file>::Type`; a resolver pass then moves the
// link to the type's own node. Nothing else derives the link, so a save has to
// keep it whichever of the two files it replaces.

// goTypeKey is a Go type's name in its package directory.
type goTypeKey struct{ dir, name string }

func goTypeKeyOf(filePath, name string) goTypeKey {
	return goTypeKey{path.Dir(filepath.ToSlash(filePath)), name}
}

// goTypeOwners finds the type a Go method's member_of link belongs to when a
// batch adds or removes types.
type goTypeOwners struct {
	g       graph.Store
	evicted map[string]struct{}
	added   map[goTypeKey]*graph.Node
	// elsewhere caches lostTo.
	elsewhere map[goTypeKey]string
	// open are the types in fresh whose members in other files name them, and
	// gained the names that a file declares more often than before.
	open   map[string]*graph.Node
	gained map[repoName]struct{}
}

type repoName struct{ repo, name string }

// namesItsOwner reports the languages whose extractor names the type of a
// member that the file does not declare, instead of placing it in the file.
func namesItsOwner(n *graph.Node) bool {
	return n != nil && (n.Language == "rust" || n.Language == "swift") && (n.Kind == graph.KindType || n.Kind == graph.KindInterface) &&
		stringMeta(n.Meta, "receiver") == "" && n.Meta["rust_in_impl"] != true // associated types
}

// typePlace is what a name in another file needs to mean this type, besides its
// file: the module or the type around it, and in Swift its access level.
func typePlace(n *graph.Node) string {
	if !namesItsOwner(n) {
		return ""
	}
	access := ""
	if n.Language == "swift" {
		access = stringMeta(n.Meta, "visibility")
	}
	return stringMeta(n.Meta, "scope_mod") + "\x1f" + stringMeta(n.Meta, "swift_outer") + "\x1f" + access
}

func newGoTypeOwners(g graph.Store, evicted map[string]struct{}, prior, fresh []*graph.Node) *goTypeOwners {
	// By count, not by ID: the ID of a second declaration has its line.
	type declaration struct {
		repoName
		file, place string
	}
	counts := make(map[declaration]int)
	count := func(n *graph.Node, step int) {
		counts[declaration{repoName{n.RepoPrefix, n.Name}, n.FilePath, typePlace(n)}] += step
	}
	open := make(map[string]*graph.Node)
	for _, n := range fresh {
		if namesItsOwner(n) {
			open[n.ID] = n
			count(n, 1)
		}
	}
	for _, n := range prior {
		if namesItsOwner(n) {
			count(n, -1)
		}
	}
	gained := make(map[repoName]struct{})
	for d, n := range counts {
		if n > 0 {
			gained[d.repoName] = struct{}{}
		}
	}
	// A re-export that changes can lead to another type of the name, or to none.
	reexports := make(map[declaration]int)
	globs := make(map[declaration]int)
	for step, nodes := range map[int][]*graph.Node{1: fresh, -1: prior} {
		for _, n := range nodes {
			for name, sources := range resolver.RustReexportedNames(n) {
				reexports[declaration{repoName{n.RepoPrefix, name}, n.FilePath, sources}] += step
			}
			if signature := resolver.RustGlobReexportSignature(n); signature != "" {
				globs[declaration{repoName{n.RepoPrefix, ""}, n.FilePath, signature}] += step
			}
		}
	}
	for d, n := range reexports {
		if n != 0 {
			gained[d.repoName] = struct{}{}
		}
	}
	changedGlobs := make(map[string]string)
	for d, n := range globs {
		if n != 0 {
			changedGlobs[d.file] = d.repo
		}
	}
	// Open existing namesakes just as for an explicit re-export.
	for repo, names := range resolver.RustGlobOwnerNames(g, changedGlobs) {
		for _, name := range names {
			gained[repoName{repo, name}] = struct{}{}
		}
	}
	return &goTypeOwners{
		g: g, evicted: evicted, added: addedGoTypes(evicted, fresh),
		elsewhere: make(map[goTypeKey]string), open: open, gained: gained,
	}
}

// movedInFile reports a type whose ID stays, but for another place or for
// something else. Members in other files may no longer mean it.
func (o *goTypeOwners) movedInFile(edge *graph.Edge, prior *graph.Node) bool {
	if edge.Kind != graph.EdgeMemberOf || !namesItsOwner(prior) {
		return false
	}
	now := o.open[prior.ID]
	return now == nil || typePlace(now) != typePlace(prior)
}

// membersOfNamesakes opens the member_of links into the other types that have
// the name of one the batch adds. The resolver then decides between them all,
// as in a new index. It reads nothing for a batch that adds no such type.
func (o *goTypeOwners) membersOfNamesakes() []graph.EdgeReindex {
	names := make(map[string][]string) // by repository
	for n := range o.gained {
		names[n.repo] = append(names[n.repo], n.name)
	}
	others := make(map[string]*graph.Node)
	for repo, wanted := range names {
		for _, nodes := range nodesNamedInRepo(o.g, wanted, repo) {
			for _, n := range nodes {
				if _, replaced := o.evicted[n.ID]; !replaced && n.RepoPrefix == repo && namesItsOwner(n) {
					others[n.ID] = n
				}
			}
		}
	}
	if len(others) == 0 {
		return nil
	}
	in := graph.InEdgesByNodeIDsOfKinds(o.g, slices.Sorted(maps.Keys(others)), []graph.EdgeKind{graph.EdgeMemberOf})
	var moves []graph.EdgeReindex
	for _, id := range slices.Sorted(maps.Keys(others)) {
		for _, edge := range in[id] {
			if edge == nil || edge.FilePath == others[id].FilePath {
				continue
			}
			if _, reparsed := o.evicted[edge.From]; !reparsed {
				moves = append(moves, openMember(edge, others[id]))
			}
		}
	}
	return moves
}

func isLuaFunction(n *graph.Node) bool {
	return n != nil && n.Name != "" && (n.Language == "lua" || n.Language == "luau") && (n.Kind == graph.KindMethod || n.Kind == graph.KindFunction)
}

// luaCallsOfNamesakes opens the calls through a required Lua module that go to
// another function with the name of one the batch adds or puts into another
// library. The resolver then decides between them all, as in a new index. It
// reads nothing for a batch that does neither.
func luaCallsOfNamesakes(g graph.Store, evicted map[string]struct{}, prior, fresh []*graph.Node, callerSurvives func(*graph.Edge) bool) []graph.EdgeReindex {
	// By count, not by ID: the ID of a second declaration has its line.
	type declaration struct {
		repoName
		file, module string
	}
	counts := make(map[declaration]int)
	for step, nodes := range map[int][]*graph.Node{1: fresh, -1: prior} {
		for _, n := range nodes {
			if isLuaFunction(n) {
				counts[declaration{repoName{n.RepoPrefix, n.Name}, n.FilePath, stringMeta(n.Meta, graph.LuaModuleMeta)}] += step
			}
		}
	}
	names := make(map[string]map[string]struct{}) // by repository
	for d, n := range counts {
		if n > 0 {
			if names[d.repo] == nil {
				names[d.repo] = make(map[string]struct{})
			}
			names[d.repo][d.name] = struct{}{}
		}
	}
	others := make(map[string]*graph.Node)
	for repo, wanted := range names {
		for _, nodes := range nodesNamedInRepo(g, slices.Sorted(maps.Keys(wanted)), repo) {
			for _, n := range nodes {
				if isLuaFunction(n) && n.RepoPrefix == repo {
					if _, replaced := evicted[n.ID]; !replaced {
						others[n.ID] = n
					}
				}
			}
		}
	}
	if len(others) == 0 {
		return nil
	}
	ids := slices.Sorted(maps.Keys(others))
	in := graph.InEdgesByNodeIDsOfKinds(g, ids, []graph.EdgeKind{graph.EdgeCalls})
	var moves []graph.EdgeReindex
	for _, id := range ids {
		for _, edge := range in[id] {
			if edge == nil || stringMeta(edge.Meta, graph.LuaModuleMeta) == "" || !callerSurvives(edge) {
				continue
			}
			stub, _ := restubStubForEdge(edge, others[id], graph.UnresolvedMarker+others[id].Name)
			move := graph.EdgeReindex{Edge: edge, OldTo: edge.To}
			graph.StashRestubProvenance(edge)
			edge.To = stub
			moves = append(moves, move)
		}
	}
	return moves
}

func openMember(edge *graph.Edge, owner *graph.Node) graph.EdgeReindex {
	move := graph.EdgeReindex{Edge: edge, OldTo: edge.To}
	graph.StashRestubProvenance(edge)
	edge.To = graph.UnresolvedMarker + owner.Name
	return move
}

// lostTo is the one declaration the package keeps of a type whose own does not
// come back: the type moved to another file, in this batch or an earlier one.
// "" means there is none, or more than one.
func (o *goTypeOwners) lostTo(lost *graph.Node) string {
	if lost.Language != "go" {
		return ""
	}
	key := goTypeKeyOf(lost.FilePath, lost.Name)
	if id, known := o.elsewhere[key]; known {
		return id
	}
	var ids []string
	added, adds := o.added[key]
	if added != nil {
		ids = append(ids, added.ID)
	}
	for _, n := range nodesNamedInRepo(o.g, []string{lost.Name}, lost.RepoPrefix)[lost.Name] {
		if n == nil || n.Language != "go" || (n.Kind != graph.KindType && n.Kind != graph.KindInterface) ||
			n.RepoPrefix != lost.RepoPrefix || goTypeKeyOf(n.FilePath, n.Name) != key {
			continue
		}
		if _, replaced := o.evicted[n.ID]; !replaced {
			ids = append(ids, n.ID)
		}
	}
	id := ""
	if len(ids) == 1 && (added != nil || !adds) {
		id = ids[0]
	}
	o.elsewhere[key] = id
	return id
}

func nodesNamedInRepo(g graph.Store, names []string, repoPrefix string) map[string][]*graph.Node {
	if finder, ok := g.(graph.RepoNamesNodeFinder); ok {
		return finder.FindNodesByNamesInRepo(names, repoPrefix)
	}
	return g.FindNodesByNames(names)
}

// addedGoTypes finds the Go types in fresh that the batch's files did not
// declare under the same ID before. A name two of them share is left out ("").
func addedGoTypes(evicted map[string]struct{}, fresh []*graph.Node) map[goTypeKey]*graph.Node {
	var added map[goTypeKey]*graph.Node
	for _, n := range fresh {
		if n == nil || n.Language != "go" || n.Name == "" || (n.Kind != graph.KindType && n.Kind != graph.KindInterface) {
			continue
		}
		if _, known := evicted[n.ID]; known {
			continue
		}
		if added == nil {
			added = make(map[goTypeKey]*graph.Node)
		}
		key := goTypeKeyOf(n.FilePath, n.Name)
		if other, dup := added[key]; dup && (other == nil || other.ID != n.ID) {
			added[key] = nil
			continue
		}
		added[key] = n
	}
	return added
}

// linkOffLostTarget decides what becomes of edge, a link another file holds
// into a definition that does not come back (graph.EdgeKeptByOtherFile). A
// member_of link goes to the package's other declaration of the type, or else
// to the target the extractor gives it, as in a whole index of the edited tree;
// a cross-file defines link from another part of a partial type goes back to
// that file's own declaration the same way. A tests link goes with its call.
// The other kinds name their target like a reference does, and are to be parked
// like one.
func linkOffLostTarget(edge *graph.Edge, target *graph.Node, owners *goTypeOwners) (move *graph.EdgeReindex, park bool) {
	if edge.Kind != graph.EdgeMemberOf && edge.Kind != graph.EdgeDefines {
		return nil, edge.Kind != graph.EdgeTests
	}
	if edge.Kind == graph.EdgeMemberOf && namesItsOwner(target) {
		opened := openMember(edge, target)
		return &opened, false
	}
	name, inFile := strings.CutPrefix(edge.To, target.FilePath+"::")
	if !inFile || edge.FilePath == "" || edge.FilePath == target.FilePath {
		return nil, false
	}
	to := edge.FilePath + "::" + name
	if edge.Kind == graph.EdgeMemberOf {
		if other := owners.lostTo(target); other != "" {
			to = other
		}
	}
	move = &graph.EdgeReindex{Edge: edge, OldTo: edge.To}
	edge.To = to
	return move, false
}

// recordMethodOwners notes the types that moves gave a method to.
func (b *reparsePendingEnrichmentBatch) recordMethodOwners(moves []graph.EdgeReindex) {
	if b == nil {
		return
	}
	for _, move := range moves {
		if move.Edge != nil && move.Edge.Kind == graph.EdgeMemberOf && !graph.IsUnresolvedTarget(move.Edge.To) {
			b.methodOwners = append(b.methodOwners, move.Edge.To)
		}
	}
}

// recordRemovedMethodOwners notes the types, declared in other files, that the
// stages take a method from.
func (b *reparsePendingEnrichmentBatch) recordRemovedMethodOwners(stages []*incrementalBatchStage, view incrementalPriorView) {
	if b == nil {
		return
	}
	for _, stage := range stages {
		kept := make(map[string]struct{})
		for _, n := range extractionNodes(stage.result) {
			if n != nil {
				kept[n.ID] = struct{}{}
			}
		}
		for _, n := range stage.priorNodes {
			if n == nil || n.Kind != graph.KindMethod {
				continue
			}
			if _, stays := kept[n.ID]; stays {
				continue
			}
			for _, e := range view.outByNode[n.ID] {
				if e != nil && e.Kind == graph.EdgeMemberOf && !graph.IsUnresolvedTarget(e.To) {
					b.methodOwners = append(b.methodOwners, e.To)
				}
			}
		}
	}
}

// prefixedTypes copies the types that goTypeOwners knows of an extraction that
// has not had the repository prefix applied yet, with it applied, and the files
// with re-exports and the functions of luaCallsOfNamesakes.
func (idx *Indexer) prefixedTypes(nodes []*graph.Node) []*graph.Node {
	var out []*graph.Node
	for _, n := range nodes {
		if n == nil || !isLuaFunction(n) && !namesItsOwner(n) && stringMeta(n.Meta, "rust_reexports") == "" && (n.Language != "go" || (n.Kind != graph.KindType && n.Kind != graph.KindInterface)) {
			continue
		}
		c := *n
		c.ID, c.FilePath, c.RepoPrefix = idx.prefixPath(n.ID), idx.prefixPath(n.FilePath), idx.repoPrefix
		out = append(out, &c)
	}
	return out
}

// linksToAddedTypes moves the member_of links that wait on the extractor's
// target in the other files of a package to the type the batch adds there. It
// lists the repository's file paths, so it runs only for a batch that adds a
// Go type.
func (o *goTypeOwners) linksToAddedTypes() []graph.EdgeReindex {
	byDir := make(map[string][]*graph.Node)
	repoSet := make(map[string]struct{})
	for key, n := range o.added {
		if n != nil {
			byDir[key.dir] = append(byDir[key.dir], n)
			repoSet[n.RepoPrefix] = struct{}{}
		}
	}
	if len(byDir) == 0 {
		return nil
	}
	repos := sortedStringKeys(repoSet)
	if _, unprefixed := repoSet[""]; unprefixed {
		repos = nil // the store's only repository
	}
	// The target the extractor gives the type's methods in each other file.
	owners := make(map[string]*graph.Node)
	var waiting []string
	for file := range graph.FileNodeIdentitiesSeq(o.g, repos) {
		if !strings.HasSuffix(file.FilePath, ".go") {
			continue
		}
		for _, n := range byDir[path.Dir(filepath.ToSlash(file.FilePath))] {
			id := file.FilePath + "::" + n.Name
			if _, replaced := o.evicted[id]; !replaced && id != n.ID && file.RepoPrefix == n.RepoPrefix {
				owners[id] = n
				waiting = append(waiting, id)
			}
		}
	}
	if len(waiting) == 0 {
		return nil
	}
	// A package that declares the type twice (once per platform, say) has no
	// single owner to give the links to.
	twice := make(map[*graph.Node]struct{})
	for id := range graph.LookupExistingNodeIDs(o.g, waiting) {
		twice[owners[id]] = struct{}{}
	}
	in := o.g.GetInEdgesByNodeIDs(waiting)
	var moves []graph.EdgeReindex
	for _, id := range waiting {
		owner := owners[id]
		if _, ambiguous := twice[owner]; ambiguous {
			continue
		}
		for _, edge := range in[id] {
			if edge == nil || edge.Kind != graph.EdgeMemberOf || edge.To != id {
				continue
			}
			if _, reparsed := o.evicted[edge.From]; reparsed {
				continue
			}
			moves = append(moves, graph.EdgeReindex{Edge: edge, OldTo: id})
			edge.To = owner.ID
		}
	}
	return moves
}

// What a save reads at most for all the fields it adds: names, the nodes that
// have them, and links. It skips the fields from the first name on that doesn't
// fit, and the targets with the most links.
const (
	maxAddedFieldNames = 256
	maxAddedFieldNodes = 3_072
	maxAddedFieldLinks = 4_096
)

// storeBelow is the store under g's layers. What they add or hide is little, so
// it can tell cheaply how much there is to read.
func storeBelow(g graph.Reader) graph.Reader {
	for {
		switch layered := g.(type) {
		case *graph.DeltaWriter:
			g = layered.View()
		case *graph.OverlaidView:
			g = layered.Base()
		case graph.Unwrapper:
			g = layered.Unwrap()
		default:
			return g
		}
	}
}

// nameBudget returns whether a save may look up a name of a repository, too.
func nameBudget(g graph.Reader) func(repo, name string) bool {
	finder, bounded := g.(graph.BoundedExactNameReader)
	taken, left := make(map[[2]string]bool), maxAddedFieldNodes
	return func(repo, name string) bool {
		key := [2]string{repo, name}
		if taken[key] || !bounded {
			return true
		}
		if left <= 0 || len(taken) == maxAddedFieldNames {
			return false
		}
		page, err := finder.FindNodesByNameBounded(context.Background(), name, graph.LocalizationNodeScope{RepoAllow: map[string]bool{repo: true}}, left)
		if err != nil || page.Truncated {
			left = 0
			return false
		}
		taken[key] = true
		left -= len(page.Nodes)
		return true
	}
}

// usesOfAddedFields parks the uses in other files that may mean a Go field the
// batch adds, but are linked to something else of its name. While a type is
// missing, because it moves to another file in two saves, the uses of its
// fields are given to another field or a method, and later saves look only at
// open uses.
//
// A use names its receiver's type without the package. So it is taken only if
// its own package gets the field, or the one it is linked to. It stays if the
// type check confirmed it, or if its link leaves the package and its file may
// have a type of that name from another package.
func usesOfAddedFields(g graph.Store, evicted map[string]struct{}, fresh []*graph.Node, callerSurvives func(*graph.Edge) bool) []graph.EdgeReindex {
	type member struct{ dir, owner, name string }
	dirOf := func(filePath string) string { return path.Dir(filepath.ToSlash(filePath)) }
	memberOf := func(n *graph.Node) member {
		owner, _ := n.Meta["receiver"].(string)
		return member{dirOf(n.FilePath), owner, n.Name}
	}
	var fields []*graph.Node
	for _, n := range fresh {
		if n != nil && n.Kind == graph.KindField && n.Language == "go" {
			if _, known := evicted[n.ID]; !known {
				fields = append(fields, n)
			}
		}
	}
	slices.SortFunc(fields, func(a, b *graph.Node) int { return strings.Compare(a.ID, b.ID) })
	below := storeBelow(g)
	fits := nameBudget(below)
	added := make(map[member]bool)     // each also without one of its parts
	names := make(map[string][]string) // by repository
	for _, n := range fields {
		m := memberOf(n)
		lookup := []string{m.owner, "New" + m.owner, m.name}
		if m.owner == "" || slices.ContainsFunc(lookup, func(name string) bool { return !fits(n.RepoPrefix, name) }) {
			continue
		}
		for _, key := range []member{m, {m.dir, "", m.name}, {"", m.owner, m.name}, {m.dir, m.owner, ""}, {"", "", m.name}} {
			added[key] = true
		}
		names[n.RepoPrefix] = append(names[n.RepoPrefix], lookup...)
	}
	if len(names) == 0 {
		return nil
	}
	others := make(map[string]member)
	// Which other types a file may mean by the name of one that gets a field:
	// the directory that declares one or has a New function for it ("./"), its
	// last part, and "*" for any. A file may have the type without a visible
	// import of that directory ("") from a method, or from the root package.
	offered := make(map[goTypeKey]bool)
	for repo, wanted := range names {
		for _, nodes := range nodesNamedInRepo(g, wanted, repo) {
			for _, n := range nodes {
				if n.RepoPrefix != repo {
					continue
				}
				m, isType := memberOf(n), n.Kind == graph.KindType || n.Kind == graph.KindInterface
				from := path.Base(m.dir)
				if m.dir == "." || m.dir == repo {
					from = ""
				}
				if n.Kind == graph.KindField || n.Kind == graph.KindMethod {
					from = ""
					_, replaced := evicted[n.ID]
					if !replaced && !added[m] && (n.Kind == graph.KindMethod || added[member{"", "", m.name}]) {
						others[n.ID] = m
					}
				}
				typeName, makes := strings.CutPrefix(n.Name, "New")
				if isType {
					typeName = n.Name
				}
				signature, _ := n.Meta["signature"].(string)
				if n.Language == "go" && (isType || makes) && (!added[member{m.dir, typeName, ""}] || strings.Contains(signature, "."+typeName)) {
					for _, dir := range []string{from, "./" + m.dir, "*"} {
						offered[goTypeKey{dir, typeName}] = true
					}
				}
			}
		}
	}
	ids, links := slices.Sorted(maps.Keys(others)), make(map[string]int)
	if counter, ok := below.(graph.InDegreeForNodes); ok {
		links = counter.InDegreeForNodes(ids)
	} else {
		for id, in := range graph.InEdgeIdentitiesByNodeIDs(g, ids) {
			links[id] = len(in)
		}
	}
	slices.SortStableFunc(ids, func(a, b string) int { return links[a] - links[b] })
	total := 0
	ids = slices.DeleteFunc(ids, func(id string) bool {
		total += links[id]
		return total > maxAddedFieldLinks
	})
	if len(ids) == 0 {
		return nil
	}
	in := graph.InEdgesByNodeIDsOfKinds(g, ids, []graph.EdgeKind{graph.EdgeReads, graph.EdgeWrites, graph.EdgeReferences})
	var uses []*graph.Edge
	leaving := make(map[string]struct{}) // files whose links leave their package
	for _, id := range ids {
		to := others[id]
		for _, edge := range in[id] {
			use := member{dirOf(edge.FilePath), edgeReceiverType(edge), to.name}
			if use.owner == "" || !added[use] && !added[member{to.dir, use.owner, use.name}] && !added[member{"", use.owner, use.name}] ||
				!strings.HasSuffix(edge.FilePath, ".go") || !callerSurvives(edge) || graph.ResolvedBy(edge.EffectiveOrigin()) == "lsp" {
				continue
			}
			uses = append(uses, edge)
			if use.dir != to.dir {
				leaving[edge.FilePath] = struct{}{}
			}
		}
	}
	imports := graph.OutEdgesByNodeIDsOfKinds(g, sortedStringKeys(leaving), []graph.EdgeKind{graph.EdgeImports})
	var moves []graph.EdgeReindex
	for _, edge := range uses {
		to, dir, typeName := others[edge.To], dirOf(edge.FilePath), edgeReceiverType(edge)
		mayMean := func(i *graph.Edge) bool {
			from := i.To
			if strings.HasSuffix(from, ".go") {
				from = dirOf(from)
			}
			return offered[goTypeKey{path.Base(from), typeName}] || graph.IsUnresolvedTarget(i.To) && offered[goTypeKey{"*", typeName}]
		}
		if dir != to.dir && (offered[goTypeKey{"", typeName}] || offered[goTypeKey{"./" + dir, typeName}] || slices.ContainsFunc(imports[edge.FilePath], mayMean)) {
			continue
		}
		moves = append(moves, graph.EdgeReindex{Edge: edge, OldTo: edge.To, OldKind: edge.Kind})
		graph.StashRestubProvenance(edge)
		edge.To = graph.UnresolvedMarker + "*." + to.name
		if edge.Kind == graph.EdgeReferences {
			edge.Kind = graph.EdgeReads // what a read becomes when it is given to a method
		}
	}
	return moves
}

// keepMethodOwners points a replaced file's member_of links at the owner they
// had before the save, where the extractor named a type the file does not
// declare. It spares the save a wrong row and the pass that corrects it. known
// returns a set that has those of the given nodes that exist after the save.
//
// Only a save that replaces the file's rows may call it. One that moves them
// in place compares its links with the stored ones first, and leaves the rows
// inferred from the file at their old lines: a file whose methods belong to a
// type elsewhere must go on failing that comparison.
func keepMethodOwners(edges []*graph.Edge, reuse map[reuseKey]*reuseVal, known func(ids []string) map[string]struct{}) {
	if len(reuse) == 0 {
		return
	}
	owners := make(map[*graph.Edge]*reuseVal)
	var ids []string
	for _, e := range edges {
		// A Rust member that names no type of another file has none there.
		if e == nil || e.Kind != graph.EdgeMemberOf || e.FilePath == "" || strings.HasSuffix(e.FilePath, ".rs") {
			continue
		}
		name, own := strings.CutPrefix(e.To, e.FilePath+"::")
		if !own {
			continue
		}
		prior := reuse[reuseKey{from: e.From, kind: e.Kind, recv: edgeReceiverType(e), qualifier: edgeBindingQualifier(e).reuseKey(), name: name}]
		if prior != nil && prior.to != e.To {
			owners[e] = prior
			ids = append(ids, e.To, prior.to)
		}
	}
	if len(owners) == 0 {
		return
	}
	exists := known(ids)
	for e, prior := range owners {
		if _, declared := exists[e.To]; declared {
			continue
		}
		if _, there := exists[prior.to]; there {
			applyReuseVal(e, prior)
		}
	}
}
