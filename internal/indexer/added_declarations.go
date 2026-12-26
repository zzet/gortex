package indexer

import (
	"go/types"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// addedDeclarations is what a save declares that was not there before, and what
// is needed to tell which confirmed links that can move.
type addedDeclarations struct {
	// owners has an entry for every added name. It lists the Go types that
	// gained a member of that name; a package-level declaration has a type
	// without a name.
	owners map[string][]goTypeKey
	embeds goEmbeddings
	moves  map[addedMove]bool
}

// addedMove is one question to mayMove: a member of target's type is linked, a
// receiver of the named type stands before it, and gained has a new member of
// the same name.
type addedMove struct {
	gained, target goTypeKey
	outside        bool
	receiver       string
}

func newAddedDeclarations(g graph.Store, repoPrefix string) *addedDeclarations {
	return &addedDeclarations{
		owners: make(map[string][]goTypeKey),
		embeds: goEmbeddings{
			g: g, repoPrefix: repoPrefix, declared: make(map[string]struct{}),
			over: make(map[string][]goTypeKey), under: make(map[goTypeKey][]string),
		},
		moves: make(map[addedMove]bool),
	}
}

// addFile notes every name that fresh declares more often than prior does for
// one kind and receiver. It ignores IDs, because some contain a line and change
// when the declaration only moves. graphPath is the file's path in the store;
// the fresh nodes and edges may still lack the repository prefix.
func (a *addedDeclarations) addFile(graphPath string, prior, fresh []*graph.Node, freshEdges []*graph.Edge) {
	type declaration struct {
		kind           graph.NodeKind
		receiver, name string
	}
	counts := make(map[declaration]int)
	count := func(nodes []*graph.Node, step int) {
		for _, n := range nodes {
			if n != nil && n.Name != "" && graph.IsReferenceableSymbol(n.Kind) {
				counts[declaration{n.Kind, stringMeta(n.Meta, "receiver"), n.Name}] += step
			}
		}
	}
	count(prior, -1)
	count(fresh, 1)
	isGo := strings.HasSuffix(graphPath, ".go")
	for d, n := range counts {
		if n <= 0 {
			continue
		}
		owners := a.owners[d.name]
		if owner := goTypeKeyOf(graphPath, d.receiver); isGo && !slices.Contains(owners, owner) {
			owners = append(owners, owner)
		}
		a.owners[d.name] = owners
	}
	if isGo {
		a.embeds.addFile(graphPath, fresh, freshEdges)
	}
}

// dropReuse makes the resolver decide every reference whose name gained a
// declaration in the reparse. The captured target may have been a guess: a call
// to a method its type did not declare yet binds to another type's method of
// that name.
//
// What a type check confirmed in Go was no guess, and it stays unless the added
// declaration can take its place (mayMove): with one more declaration of the
// name the resolver often leaves the reference open, and a save does not check
// the types again. Other languages have more ways to mean an added declaration,
// such as overloads.
//
// It has to run while the store still holds the files as they were, because a
// type may lose what it embeds in the same save.
func (a *addedDeclarations) dropReuse(reuse map[reuseKey]*reuseVal) {
	for key, bind := range reuse {
		owners, added := a.owners[key.name]
		if added && (!confirmedGoBind(key, bind) || a.mayMove(key, bind, owners)) {
			poisonReuse(reuse, key)
		}
	}
}

// dropReuseOfMoreReferences drops the confirmed links that dropReuse kept if
// their function now has such references on more lines than were confirmed. One
// of them may mean the added declaration, and nothing here tells which. Two
// references on one line are one link in the store, so they count once.
func (a *addedDeclarations) dropReuseOfMoreReferences(reuse map[reuseKey]*reuseVal, fresh []*graph.Edge) {
	confirmed := make(map[*reuseVal]reuseKey)
	for key, bind := range reuse {
		if _, added := a.owners[key.name]; added && confirmedGoBind(key, bind) {
			confirmed[bind] = key
		}
	}
	if len(confirmed) == 0 {
		return
	}
	lines := make(map[*reuseVal]map[int]struct{})
	for _, e := range fresh {
		bind := lookupReuseVal(reuse, e)
		if _, ok := confirmed[bind]; !ok {
			continue
		}
		if lines[bind] == nil {
			lines[bind] = make(map[int]struct{})
		}
		lines[bind][e.Line] = struct{}{}
	}
	for bind, key := range confirmed {
		if len(lines[bind]) > bind.lines {
			poisonReuse(reuse, key)
		}
	}
}

// confirmedGoBind reports a link that a type check made in a Go file.
func confirmedGoBind(key reuseKey, bind *reuseVal) bool {
	file, _, _ := strings.Cut(key.from, "::")
	return bind != nil && bind.target != nil && bind.origin == graph.OriginLSPResolved && strings.HasSuffix(file, ".go")
}

// mayMove reports whether a reference that is confirmed to mean bind's target
// can mean a member that one of owners gained.
func (a *addedDeclarations) mayMove(key reuseKey, bind *reuseVal, owners []goTypeKey) bool {
	target, outside := goMemberOwner(bind.target)
	if target.name == "" && bind.target.Kind == graph.KindMethod {
		return len(owners) > 0 // a method, and nothing says whose
	}
	for _, gained := range owners {
		if gained == target {
			return true // declared twice
		}
		if gained.name == "" || target.name == "" {
			continue // a member never means a package-level declaration
		}
		move := addedMove{gained, target, outside, goReceiverBaseName(key.recv)}
		may, known := a.moves[move]
		if !known {
			may = a.embeds.reachesBoth(move, bind.target)
			a.moves[move] = may
		}
		if may {
			return true
		}
	}
	return false
}

// goMemberOwner is the type that declares the member n, without a name if n is
// no member. A type outside the repositories has its import path as directory.
func goMemberOwner(n *graph.Node) (owner goTypeKey, outside bool) {
	if rest, ok := strings.CutPrefix(n.ID, "ext::go:"); ok {
		pkg, member, _ := strings.Cut(rest, "::")
		name, _, isMember := strings.Cut(member, ".")
		if !isMember {
			name = ""
		}
		return goTypeKey{pkg, name}, true
	}
	return goTypeKeyOf(n.FilePath, goReceiverBaseName(stringMeta(n.Meta, "receiver"))), false
}

// goReceiverBaseName is a receiver's type name without pointer, package and
// type arguments.
func goReceiverBaseName(receiver string) string {
	name, _, _ := strings.Cut(strings.TrimLeft(receiver, "*"), "[")
	return name[strings.LastIndex(name, ".")+1:]
}

// goEmbeddings answers which Go types get their members from which others: what
// the store says from before the save, and what the reparsed files say now.
type goEmbeddings struct {
	g          graph.Store
	repoPrefix string
	declared   map[string]struct{}    // the types that the reparsed files declare
	over       map[string][]goTypeKey // an embedded type's name -> the types that embed it
	under      map[goTypeKey][]string // a type -> the names it embeds
}

// goEmbeddingLimit is how many types a walk visits before it gives up.
const goEmbeddingLimit = 256

// A defined type (`type X Y`) has the promoted fields of Y, and an alias has
// everything.
var goEmbeddingKinds = []graph.EdgeKind{graph.EdgeComposes, graph.EdgeExtends, graph.EdgeAliases}

func (x *goEmbeddings) addFile(graphPath string, nodes []*graph.Node, edges []*graph.Edge) {
	for _, n := range nodes {
		if isGoType(n) {
			x.declared[n.Name] = struct{}{}
		}
	}
	for _, e := range edges {
		if e == nil || !slices.Contains(goEmbeddingKinds, e.Kind) {
			continue
		}
		if _, name, ok := strings.Cut(e.From, "::"); ok {
			from, to := goTypeKeyOf(graphPath, name), goLinkedTypeName(e.To)
			x.over[to] = append(x.over[to], from)
			x.under[from] = append(x.under[from], to)
		}
	}
}

// reachesBoth reports whether a value on which move.target's member was found
// can have a type that also reaches the one move.gained has now. Such a type is
// or embeds both of them, at any depth.
func (x *goEmbeddings) reachesBoth(move addedMove, target *graph.Node) bool {
	// Behind the target's own type its member is the closer one.
	gained, ok := x.above(move.gained, x.repoPrefix, move.target)
	if !ok {
		return true
	}
	if move.outside {
		// What embeds the target's type outside the repositories is not known.
		named := move.receiver == move.target.name && !hasGoTypeNamed(gained, move.receiver)
		return !named && x.reachesOutside(gained)
	}
	targets, ok := x.above(move.target, target.RepoPrefix, goTypeKey{})
	if !ok {
		return true
	}
	// The receiver's type narrows it down, unless it was guessed wrong and does
	// not lead to the target at all.
	known := move.receiver != "" && hasGoTypeNamed(targets, move.receiver)
	for key := range gained {
		if _, both := targets[key]; both && (!known || key.name == move.receiver) {
			return true
		}
	}
	return false
}

func hasGoTypeNamed(types map[goTypeKey]struct{}, name string) bool {
	for key := range types {
		if key.name == name {
			return true
		}
	}
	return false
}

// above returns start and every type that embeds it, directly or through
// others, without the ones behind stop. An open link has only the embedded
// type's name and a resolved one may lead to another type of that name, so all
// types of the name count. It returns false when there are too many.
func (x *goEmbeddings) above(start goTypeKey, startRepo string, stop goTypeKey) (map[goTypeKey]struct{}, bool) {
	found := map[goTypeKey]struct{}{start: {}}
	asked := make(map[string]struct{})
	for level := []string{start.name}; len(level) > 0; {
		var ids, next []string
		visit := func(key goTypeKey) {
			if _, seen := found[key]; seen || key == stop {
				return
			}
			found[key] = struct{}{}
			if _, seen := asked[key.name]; !seen {
				next = append(next, key.name)
			}
		}
		for _, name := range level {
			asked[name] = struct{}{}
		}
		for _, name := range level {
			for _, key := range x.over[name] {
				visit(key)
			}
			ids = append(ids, graph.UnresolvedNameCandidateIDsForName(name, x.repoPrefix)...)
		}
		ids = append(ids, x.typeIDs(level, x.repoPrefix)...)
		if startRepo != x.repoPrefix {
			ids = append(ids, x.typeIDs(level, startRepo)...)
		}
		for _, edges := range graph.InEdgesByNodeIDsOfKinds(x.g, ids, goEmbeddingKinds) {
			for _, e := range edges {
				if key, ok := goLinkingType(e); ok {
					visit(key)
				}
			}
		}
		if len(found) > goEmbeddingLimit {
			return nil, false
		}
		slices.Sort(next)
		level = slices.Compact(next)
	}
	return found, true
}

// reachesOutside reports whether one of types embeds, directly or through
// others, a type that the repository does not declare.
func (x *goEmbeddings) reachesOutside(from map[goTypeKey]struct{}) bool {
	asked := make(map[string]struct{})
	names := make(map[string]struct{})
	embedded := make(map[string]struct{})
	for key := range from {
		names[key.name] = struct{}{}
		for _, name := range x.under[key] {
			embedded[name] = struct{}{}
		}
	}
	for len(names) > 0 {
		level := slices.Sorted(maps.Keys(names))
		for _, name := range level {
			asked[name] = struct{}{}
		}
		if len(asked) > goEmbeddingLimit {
			return true
		}
		for _, edges := range graph.OutEdgesByNodeIDsOfKinds(x.g, x.typeIDs(level, x.repoPrefix), goEmbeddingKinds) {
			for _, e := range edges {
				embedded[goLinkedTypeName(e.To)] = struct{}{}
			}
		}
		for key, under := range x.under {
			if _, ok := names[key.name]; ok {
				for _, name := range under {
					embedded[name] = struct{}{}
				}
			}
		}
		stored := nodesNamedInRepo(x.g, slices.Collect(maps.Keys(embedded)), x.repoPrefix)
		names = make(map[string]struct{})
		for name := range embedded {
			_, declared := x.declared[name]
			if !declared && !slices.ContainsFunc(stored[name], isGoType) {
				// `type ID string` has nothing from outside; error has a method.
				if types.Universe.Lookup(name) == nil || name == "error" {
					return true
				}
				continue
			}
			if _, seen := asked[name]; !seen {
				names[name] = struct{}{}
			}
		}
		embedded = make(map[string]struct{})
	}
	return false
}

// typeIDs are the IDs of the Go types with these names in one repository.
func (x *goEmbeddings) typeIDs(names []string, repoPrefix string) []string {
	var ids []string
	for _, nodes := range nodesNamedInRepo(x.g, names, repoPrefix) {
		for _, n := range nodes {
			if isGoType(n) {
				ids = append(ids, n.ID)
			}
		}
	}
	return ids
}

func nodesNamedInRepo(g graph.Store, names []string, repoPrefix string) map[string][]*graph.Node {
	if finder, ok := g.(graph.RepoNamesNodeFinder); ok {
		return finder.FindNodesByNamesInRepo(names, repoPrefix)
	}
	named := g.FindNodesByNames(names)
	for name, nodes := range named {
		named[name] = slices.DeleteFunc(slices.Clone(nodes), func(n *graph.Node) bool {
			return n == nil || n.RepoPrefix != repoPrefix
		})
	}
	return named
}

func isGoType(n *graph.Node) bool {
	return n != nil && n.Language == "go" && (n.Kind == graph.KindType || n.Kind == graph.KindInterface)
}

// goLinkingType is the Go type that e starts at.
func goLinkingType(e *graph.Edge) (goTypeKey, bool) {
	if e == nil {
		return goTypeKey{}, false
	}
	file, name, ok := strings.Cut(e.From, "::")
	if !ok || path.Ext(file) != ".go" {
		return goTypeKey{}, false
	}
	return goTypeKeyOf(file, name), true
}

// goLinkedTypeName is the name of the type a link leads to, resolved or not.
func goLinkedTypeName(to string) string {
	return to[strings.LastIndexAny(to, ":.")+1:]
}
