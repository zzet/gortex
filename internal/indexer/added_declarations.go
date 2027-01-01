package indexer

import (
	"go/token"
	"go/types"
	"maps"
	"path"
	"slices"
	"strings"
	"sync"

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
	// dropped are the reuse keys dropReuse and dropReuseOfMoreReferences
	// opened, so a deletion importer does not bind those calls again by line.
	dropped []reuseKey
}

// addedMove is one question to mayMove: a member of target's type is linked, a
// receiver of the named type stands before it, and gained has a new member of
// the same name.
type addedMove struct {
	gained, target goTypeKey
	outside        bool
	receiver       string
}

// ownModules gives the Go module path of the repository with this prefix.
func newAddedDeclarations(g graph.Store, repoPrefix string, ownModules func() map[string]string) *addedDeclarations {
	return &addedDeclarations{
		owners: make(map[string][]goTypeKey),
		embeds: goEmbeddings{
			g: g, repoPrefix: repoPrefix,
			module:   sync.OnceValue(func() string { return ownModules()[repoPrefix] }),
			declared: make(map[goTypeKey]struct{}),
			over:     make(map[string][]goTypeKey), under: make(map[goTypeKey][]goEmbedded),
			stored: make(map[goRepoName][]*graph.Node), embedders: make(map[goRepoName][]goTypeKey),
			below: make(map[goTypeKey]goBelow), outside: make(map[goTypeKey]bool),
		},
		moves: make(map[addedMove]bool),
	}
}

// declarationKey is a declaration's kind, receiver, name and language: one
// entry addFile returns.
type declarationKey struct {
	kind                     graph.NodeKind
	receiver, name, language string
}

// addFile notes every name that fresh declares more often than prior does for
// one kind, receiver, place and language, and returns those declarations
// without their place, for rebindIntroducedNames. It ignores IDs, because some
// contain a line and change when the declaration only moves, and the line in the
// name of an anonymous Java class. Of several declarations with one ID, such as
// a field and a method of the same name in Rust, the store has only the last
// one, so only that one counts in fresh.
// graphPath is the file's path in the store; the fresh nodes and edges may
// still lack the repository prefix.
//
// A declaration whose language changes counts as added, such as one in a header
// detected as C before an edit and as C++ after it, or in a script block or code
// fence whose language changes. That save reads its references again once,
// which costs time but loses nothing: they may bind differently now.
func (a *addedDeclarations) addFile(graphPath string, prior, fresh []*graph.Node, freshEdges []*graph.Edge) []declarationKey {
	type declaration struct {
		kind                            graph.NodeKind
		receiver, name, place, language string
	}
	counts := make(map[declaration]int)
	count := func(nodes []*graph.Node, step int) {
		for _, n := range nodes {
			if n != nil && n.Name != "" && graph.IsReferenceableSymbol(n.Kind) {
				counts[declaration{n.Kind, withoutAnonymousLines(stringMeta(n.Meta, "receiver")), withoutAnonymousLines(n.Name), typePlace(n), n.Language}] += step
			}
		}
	}
	count(prior, -1)
	stored, _ := storedExtractionIdentities(fresh, nil)
	count(stored, 1)
	isGo := strings.HasSuffix(graphPath, ".go")
	var added []declarationKey
	seen := make(map[declarationKey]struct{})
	for d, n := range counts {
		if n <= 0 {
			continue
		}
		// Two places give one key only for Rust and Swift types.
		key := declarationKey{d.kind, d.receiver, d.name, d.language}
		if _, dup := seen[key]; !dup {
			seen[key] = struct{}{}
			added = append(added, key)
		}
		owners := a.owners[d.name]
		if owner := goTypeKeyOf(graphPath, d.receiver); isGo && !slices.Contains(owners, owner) {
			owners = append(owners, owner)
		}
		a.owners[d.name] = owners
	}
	// Two types of a name can also swap their places, and with them their IDs.
	places := make(map[string]string)
	for _, n := range prior {
		if namesItsOwner(n) {
			_, id, _ := strings.Cut(n.ID, "::")
			places[id] = typePlace(n)
		}
	}
	for _, n := range stored {
		_, id, _ := strings.Cut(n.ID, "::")
		place, known := places[id]
		if _, noted := a.owners[n.Name]; known && !noted && place != typePlace(n) {
			a.owners[n.Name] = nil
		}
	}
	if isGo {
		a.embeds.addFile(graphPath, fresh, freshEdges)
	}
	return added
}

// addStored notes the names that added files, which are in the store already,
// declare or import for others.
func (a *addedDeclarations) addStored(files map[string][]*graph.Node) {
	for file, nodes := range files {
		a.addFile(file, nil, nodes, nil)
		for _, n := range nodes {
			if n == nil || n.Kind != graph.KindFile {
				continue
			}
			passed, _ := n.Meta[graph.PyReexportsMeta].(map[string]any)
			for name := range passed {
				a.owners[name] = append(a.owners[name], goTypeKey{})
			}
		}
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
			a.dropped = append(a.dropped, key)
		}
	}
}

// dropLineReuse forgets the line binds of calls whose plain reuse key an added
// declaration opened. Line reuse exists so a deletion can poison the shared key
// and still restore a surviving call; it must not put back a call that this
// save left open because the added declaration may take it.
func (a *addedDeclarations) dropLineReuse(lines map[lineReuseKey]*reuseVal) {
	if a == nil || len(lines) == 0 || len(a.dropped) == 0 {
		return
	}
	for lineKey := range lines {
		for _, key := range a.dropped {
			if withoutAnonymousLines(lineKey.from) == withoutAnonymousLines(key.from) && lineKey.kind == key.kind && lineKey.name == key.name {
				delete(lines, lineKey)
				break
			}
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
			a.dropped = append(a.dropped, key)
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
// the store says from before the save, and what the reparsed files say now. It
// lives for one save and asks the store only once for each type.
type goEmbeddings struct {
	g          graph.Store
	repoPrefix string
	module     func() string

	// What the reparsed files say.
	declared map[goTypeKey]struct{}
	over     map[string][]goTypeKey // an embedded type's name -> the types that embed it
	under    map[goTypeKey][]goEmbedded

	// What was asked already.
	stored    map[goRepoName][]*graph.Node // the types of a name
	embedders map[goRepoName][]goTypeKey   // the types that embed a type of that name
	below     map[goTypeKey]goBelow
	outside   map[goTypeKey]bool // reachesOutside of what is above a type
}

type goRepoName struct{ repo, name string }

// goEmbedded is one type that another type in file embeds.
type goEmbedded struct {
	file    string
	link    *graph.Edge
	written string     // the type as the file has it, only known for a struct's field
	imports []goImport // of the file
}

type goImport struct{ alias, path string }

// goBelow is what a type embeds directly: types of the repository, and whether
// there is one that is not, or that may not be.
type goBelow struct {
	types   []goTypeKey
	outside bool
}

// goEmbeddingLimit is how many types a walk visits before it gives up.
const goEmbeddingLimit = 256

// A defined type (`type X Y`) has the promoted fields of Y, and an alias has
// everything.
var goEmbeddingKinds = []graph.EdgeKind{graph.EdgeComposes, graph.EdgeExtends, graph.EdgeAliases}

func (x *goEmbeddings) addFile(graphPath string, nodes []*graph.Node, edges []*graph.Edge) {
	fields := make(map[string]*graph.Node)
	var imports []goImport
	for _, n := range nodes {
		switch {
		case isGoType(n):
			x.declared[goTypeKeyOf(graphPath, n.Name)] = struct{}{}
		case n != nil && n.Kind == graph.KindField:
			fields[n.ID] = n
		case n != nil && n.Kind == graph.KindImport:
			imports = append(imports, goImportOf(n))
		}
	}
	for _, e := range edges {
		if e == nil || !slices.Contains(goEmbeddingKinds, e.Kind) {
			continue
		}
		if _, name, ok := strings.Cut(e.From, "::"); ok {
			from, to := goTypeKeyOf(graphPath, name), goLinkedTypeName(e.To)
			x.over[to] = append(x.over[to], from)
			x.under[from] = append(x.under[from], goEmbedded{graphPath, e, goFieldType(fields[goEmbeddedFieldID(e)]), imports})
		}
	}
}

// goEmbeddedFieldID is the ID of the field that an embedded type gives a struct.
func goEmbeddedFieldID(e *graph.Edge) string {
	return e.From + "." + goLinkedTypeName(e.To)
}

func goFieldType(field *graph.Node) string {
	if field == nil {
		return ""
	}
	return stringMeta(field.Meta, "field_type")
}

func goImportOf(n *graph.Node) goImport {
	return goImport{stringMeta(n.Meta, "alias"), stringMeta(n.Meta, "path")}
}

// reachesBoth reports whether a value on which move.target's member was found
// can have a type that also reaches the one move.gained has now. Such a type is
// or embeds both of them, at any depth.
func (x *goEmbeddings) reachesBoth(move addedMove, target *graph.Node) bool {
	if move.outside {
		// What embeds the target's type outside the repositories is not known.
		// The directory of such a type is an import path, so it can't end the
		// walk: a folder of the repository may have the same path.
		gained, ok := x.above(move.gained, x.repoPrefix, goTypeKey{})
		if !ok {
			return true
		}
		if move.receiver == move.target.name && !hasGoTypeNamed(gained, move.receiver) {
			return false
		}
		may, known := x.outside[move.gained]
		if !known {
			may = x.reachesOutside(gained)
			x.outside[move.gained] = may
		}
		return may
	}
	// Behind the target's own type its member is the closer one.
	gained, ok := x.above(move.gained, x.repoPrefix, move.target)
	if !ok {
		return true
	}
	targets, ok := x.above(move.target, target.RepoPrefix, goTypeKey{})
	if !ok {
		return true
	}
	// The receiver narrows it down to the types of its name. But it is only a
	// name, and the parser may have guessed it: if no type of that name has the
	// target's member, the type check found the member on something else. Then the
	// receiver says nothing, and each type that reaches both counts.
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
		for _, name := range level {
			asked[name] = struct{}{}
		}
		x.loadEmbedders(level, x.repoPrefix)
		if startRepo != x.repoPrefix {
			x.loadEmbedders(level, startRepo)
		}
		var next []string
		visit := func(keys []goTypeKey) {
			for _, key := range keys {
				if _, seen := found[key]; seen || key == stop {
					continue
				}
				found[key] = struct{}{}
				if _, seen := asked[key.name]; !seen {
					next = append(next, key.name)
				}
			}
		}
		for _, name := range level {
			visit(x.over[name])
			visit(x.embedders[goRepoName{x.repoPrefix, name}])
			if startRepo != x.repoPrefix {
				visit(x.embedders[goRepoName{startRepo, name}])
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

// loadEmbedders fills embedders for the types with these names in one
// repository, and for the open links to such a name.
func (x *goEmbeddings) loadEmbedders(names []string, repo string) {
	var ids []string
	nameOf := make(map[string]string)
	missing := slices.DeleteFunc(slices.Clone(names), func(name string) bool {
		_, known := x.embedders[goRepoName{repo, name}]
		return known
	})
	stored := x.typesNamed(missing, repo)
	for _, name := range missing {
		x.embedders[goRepoName{repo, name}] = nil
		own := graph.UnresolvedNameCandidateIDsForName(name, x.repoPrefix)
		for _, n := range stored[name] {
			own = append(own, n.ID)
		}
		for _, id := range own {
			nameOf[id] = name
		}
		ids = append(ids, own...)
	}
	if len(ids) == 0 {
		return
	}
	for id, edges := range graph.InEdgesByNodeIDsOfKinds(x.g, ids, goEmbeddingKinds) {
		at := goRepoName{repo, nameOf[id]}
		for _, e := range edges {
			if key, ok := goLinkingType(e); ok {
				x.embedders[at] = append(x.embedders[at], key)
			}
		}
	}
}

// reachesOutside reports whether one of these types embeds, directly or through
// others, a type that the repository does not declare, or may do so.
func (x *goEmbeddings) reachesOutside(from map[goTypeKey]struct{}) bool {
	seen := maps.Clone(from)
	for level := slices.Collect(maps.Keys(from)); len(level) > 0; {
		if len(seen) > goEmbeddingLimit {
			return true
		}
		x.loadBelow(level)
		var next []goTypeKey
		for _, key := range level {
			if x.below[key].outside {
				return true
			}
			for _, embedded := range x.below[key].types {
				if _, known := seen[embedded]; !known {
					seen[embedded] = struct{}{}
					next = append(next, embedded)
				}
			}
		}
		level = next
	}
	return false
}

// loadBelow fills below for these types.
func (x *goEmbeddings) loadBelow(keys []goTypeKey) {
	embedded := make(map[goTypeKey][]goEmbedded)
	var names []string
	for _, key := range keys {
		if _, known := x.below[key]; !known {
			embedded[key] = slices.Clone(x.under[key])
			names = append(names, key.name)
		}
	}
	if len(embedded) == 0 {
		return
	}
	x.addStoredEmbedded(embedded, names)
	candidates := make(map[goTypeKey][]goTypeKey)
	names = nil
	for key, all := range embedded {
		var below goBelow
		for _, one := range all {
			to, found := x.embeddedType(one)
			below.outside = below.outside || !found
			if found {
				candidates[key] = append(candidates[key], to)
				names = append(names, to.name)
			}
		}
		x.below[key] = below
	}
	stored := x.typesNamed(names, x.repoPrefix)
	for key, all := range candidates {
		below := x.below[key]
		for _, to := range all {
			_, declared := x.declared[to]
			switch {
			case declared || slices.ContainsFunc(stored[to.name], func(n *graph.Node) bool { return goTypeKeyOf(n.FilePath, n.Name) == to }):
				below.types = append(below.types, to)
			case types.Universe.Lookup(to.name) == nil || to.name == "error":
				below.outside = true
			} // `type ID string` has nothing from outside; error has a method.
		}
		x.below[key] = below
	}
}

// addStoredEmbedded adds what the store has for the types in embedded, which
// have these names.
func (x *goEmbeddings) addStoredEmbedded(embedded map[goTypeKey][]goEmbedded, names []string) {
	var ids []string
	for _, nodes := range x.typesNamed(names, x.repoPrefix) {
		for _, n := range nodes {
			if _, wanted := embedded[goTypeKeyOf(n.FilePath, n.Name)]; wanted {
				ids = append(ids, n.ID)
			}
		}
	}
	if len(ids) == 0 {
		return
	}
	var links []*graph.Edge
	var fieldIDs, files []string
	for _, edges := range graph.OutEdgesByNodeIDsOfKinds(x.g, ids, goEmbeddingKinds) {
		for _, e := range edges {
			if _, ok := goLinkingType(e); ok {
				file, _, _ := strings.Cut(e.From, "::")
				links, fieldIDs, files = append(links, e), append(fieldIDs, goEmbeddedFieldID(e)), append(files, file)
			}
		}
	}
	if len(links) == 0 {
		return
	}
	slices.Sort(files)
	var importIDs []string
	for _, edges := range graph.OutEdgesByNodeIDsOfKinds(x.g, slices.Compact(files), []graph.EdgeKind{graph.EdgeContains}) {
		for _, e := range edges {
			if e != nil && strings.HasPrefix(e.To, e.From+"::import::") {
				importIDs = append(importIDs, e.To)
			}
		}
	}
	nodes := x.g.GetNodesByIDs(append(fieldIDs, importIDs...))
	imports := make(map[string][]goImport)
	for _, id := range importIDs {
		if n := nodes[id]; n != nil {
			file, _, _ := strings.Cut(id, "::")
			imports[file] = append(imports[file], goImportOf(n))
		}
	}
	for _, e := range links {
		key, _ := goLinkingType(e)
		file, _, _ := strings.Cut(e.From, "::")
		embedded[key] = append(embedded[key], goEmbedded{file, e, goFieldType(nodes[goEmbeddedFieldID(e)]), imports[file]})
	}
}

// embeddedType is the type of the repository that e means, which may turn out
// not to be declared. It returns false for a type of another package that is not
// in the repository or that can't be told.
func (x *goEmbeddings) embeddedType(e goEmbedded) (goTypeKey, bool) {
	name := goLinkedTypeName(e.link.To)
	own := goTypeKeyOf(e.file, name)
	if !token.IsExported(name) {
		return own, true // no other package's type has such a name
	}
	if !graph.IsUnresolvedTarget(e.link.To) {
		file, _, _ := strings.Cut(e.link.To, "::")
		if path.Ext(file) != ".go" || x.repoPrefix != "" && !strings.HasPrefix(file, x.repoPrefix+"/") {
			return goTypeKey{}, false
		}
		// Only the type check looks at the package, the resolver may go by name.
		if e.link.Origin == graph.OriginLSPResolved {
			return goTypeKeyOf(file, name), true
		}
	}
	if e.written == "" {
		// An interface's, a defined type's or an alias's: the package is not kept.
		return own, len(e.imports) == 0
	}
	written, _, _ := strings.Cut(strings.TrimLeft(e.written, "* "), "[")
	pkg, _, qualified := strings.Cut(written, ".")
	if !qualified {
		return own, true
	}
	// The name of a package can differ from the last element of its path, as in
	// gopkg.in/yaml.v3. Without an alias such an import is not found here, and
	// the type counts as one outside the repository on purpose.
	for _, imported := range e.imports {
		if imported.alias == pkg || imported.alias == "" && path.Base(imported.path) == pkg {
			dir, ok := x.ownPackageDir(imported.path)
			return goTypeKey{dir, name}, ok
		}
	}
	return goTypeKey{}, false
}

// ownPackageDir is the directory of a package of the repository's own module.
func (x *goEmbeddings) ownPackageDir(importPath string) (string, bool) {
	module := x.module()
	rel, ok := strings.CutPrefix(importPath, module)
	if module == "" || !ok || rel != "" && rel[0] != '/' {
		return "", false
	}
	return path.Join(x.repoPrefix, ".", rel), true
}

// typesNamed returns the Go types with these names in one repository.
func (x *goEmbeddings) typesNamed(names []string, repo string) map[string][]*graph.Node {
	var missing []string
	for _, name := range names {
		if _, known := x.stored[goRepoName{repo, name}]; !known {
			x.stored[goRepoName{repo, name}] = nil
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		for name, nodes := range nodesNamedInRepo(x.g, missing, repo) {
			x.stored[goRepoName{repo, name}] = slices.DeleteFunc(slices.Clone(nodes), func(n *graph.Node) bool { return !isGoType(n) || n.RepoPrefix != repo })
		}
	}
	named := make(map[string][]*graph.Node, len(names))
	for _, name := range names {
		named[name] = x.stored[goRepoName{repo, name}]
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
