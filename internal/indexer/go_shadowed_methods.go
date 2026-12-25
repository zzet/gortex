package indexer

import (
	"context"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

// goMethodKey names a Go method by the directory of its package, its receiver
// type and its name. Without a name it stands for the type.
type goMethodKey struct {
	dir, receiver, name string
}

// goMethodKeyOf returns the key of a Go method or type.
func goMethodKeyOf(n *graph.Node) (goMethodKey, bool) {
	if n == nil || !strings.HasSuffix(n.FilePath, ".go") {
		return goMethodKey{}, false
	}
	dir := path.Dir(n.FilePath)
	if isGoType(n) {
		return goMethodKey{dir, n.Name, ""}, true
	}
	receiver := stringMeta(n.Meta, "receiver")
	return goMethodKey{dir, receiver, n.Name}, n.Kind == graph.KindMethod && receiver != ""
}

// addedGoMethods returns the methods that fresh declares and prior does not,
// except those of a type that is new too: nothing can have called them yet.
func addedGoMethods(prior, fresh []*graph.Node) map[goMethodKey]struct{} {
	added := make(map[goMethodKey]struct{})
	for _, n := range fresh {
		if key, ok := goMethodKeyOf(n); ok {
			added[key] = struct{}{}
		}
	}
	for _, n := range prior {
		if key, ok := goMethodKeyOf(n); ok {
			delete(added, key)
		}
	}
	methods := make(map[goMethodKey]struct{})
	for key := range added {
		if _, isNew := added[goMethodKey{key.dir, key.receiver, ""}]; !isNew {
			methods[key] = struct{}{}
		}
	}
	return methods
}

// goShadowSearch finds the references that move to a method added to a type
// which had it from an embedded one until then. g holds the references as they
// were bound before.
//
// A save moves only what the resolver can bind to the new method, and back when
// that method is removed again. With reread, the files of the references are
// read and type-checked again, so the search returns all that can move.
type goShadowSearch struct {
	ctx    context.Context
	g      graph.Reader
	repo   string
	module func(dir string) string // the module path of the go.mod in a directory, or ""
	reread bool

	err      error
	added    map[goMethodKey]struct{}
	types    map[string][]*graph.Node // the repository's types by name
	embedded map[string][]goEmbedded  // by type ID
	packages map[string]string        // import paths by directory
}

// goEmbedded is what one embedded field stands for.
type goEmbedded struct {
	types    []*graph.Node // of the repository
	external bool          // it can be a type of another module
}

// goShadowUsers holds the types that have an added method, by name.
type goShadowUsers map[string][]*graph.Node

func (u goShadowUsers) has(t *graph.Node) bool {
	return hasNode(u[t.Name], t)
}

func hasNode(nodes []*graph.Node, n *graph.Node) bool {
	return slices.ContainsFunc(nodes, func(o *graph.Node) bool { return o.ID == n.ID })
}

// goShadowedReference is a reference to a hidden method.
type goShadowedReference struct {
	edge *graph.Edge
	// receiver is the recorded type of the receiver, or "".
	receiver string
	users    goShadowUsers
	// methods are the Go methods that have the name of the hidden one.
	methods []*graph.Node
}

func (s *goShadowSearch) references(added map[goMethodKey]struct{}) ([]goShadowedReference, error) {
	s.added = added
	s.types = make(map[string][]*graph.Node)
	s.embedded = make(map[string][]goEmbedded)
	s.packages = make(map[string]string)

	receivers := make(map[string]struct{})
	for key := range added {
		receivers[key.receiver] = struct{}{}
	}
	s.loadTypes(sortedStringKeys(receivers)...)
	type owned struct {
		owner *graph.Node
		name  string
	}
	var owners []owned
	ids := make(map[string]struct{})
	for key := range added {
		for _, t := range s.typesInDir(key.dir, key.receiver) {
			owners = append(owners, owned{t, key.name})
			ids[t.ID] = struct{}{}
		}
	}
	out := s.g.GetOutEdgesByNodeIDs(sortedStringKeys(ids))
	owners = slices.DeleteFunc(owners, func(o owned) bool {
		return !slices.ContainsFunc(out[o.owner.ID], s.isEmbedding)
	})
	names := make(map[string]struct{})
	for _, o := range owners {
		names[o.name] = struct{}{}
	}
	methods := make(map[string][]*graph.Node, len(names))
	s.visitNames(sortedStringKeys(names), func(n *graph.Node) {
		if n.Kind == graph.KindMethod && n.Language == "go" {
			methods[n.Name] = append(methods[n.Name], n)
		}
	})

	var refs []goShadowedReference
	for _, o := range owners {
		var bound []*graph.Edge
		for _, edges := range s.g.GetInEdgesByNodeIDs(s.hidden(o.owner, o.name, methods[o.name])) {
			for _, e := range edges {
				if e != nil && s.owns(e.FilePath) &&
					(e.Kind == graph.EdgeCalls || e.Kind == graph.EdgeSpawns || e.Kind == graph.EdgeReferences) {
					bound = append(bound, e)
				}
			}
		}
		if len(bound) == 0 {
			continue
		}
		users := s.users(o.owner, o.name, methods[o.name])
		for _, e := range bound {
			receiver := edgeReceiverType(e)
			if receiver != "" && users[receiver] == nil {
				if stringMeta(e.Meta, "receiver_ctor") == "" {
					continue
				}
				receiver = "" // guessed from the name of a constructor
			}
			refs = append(refs, goShadowedReference{e, receiver, users, methods[o.name]})
		}
	}
	refs = s.confirm(refs)
	if s.err != nil {
		return nil, s.err
	}
	return refs, s.ctx.Err()
}

func (s *goShadowSearch) owns(file string) bool {
	_, owned := builderRelPath(s.repo, file)
	return owned && strings.HasSuffix(file, ".go")
}

func isGoType(n *graph.Node) bool {
	return n.Kind == graph.KindType || n.Kind == graph.KindInterface
}

func (s *goShadowSearch) visitNames(names []string, yield func(*graph.Node)) {
	if s.err != nil {
		return
	}
	s.err = graph.VisitNodesByNamesContext(s.ctx, s.g, names, func(n *graph.Node) bool {
		if n != nil {
			yield(n)
		}
		return true
	})
}

func (s *goShadowSearch) loadTypes(names ...string) {
	var missing []string
	for _, name := range names {
		if _, loaded := s.types[name]; !loaded && name != "" {
			s.types[name] = nil
			missing = append(missing, name)
		}
	}
	s.visitNames(missing, func(n *graph.Node) {
		if isGoType(n) && s.owns(n.FilePath) {
			s.types[n.Name] = append(s.types[n.Name], n)
		}
	})
}

// typesInDir returns the types of a name in dir. There can be several, for
// different build tags.
func (s *goShadowSearch) typesInDir(dir, name string) []*graph.Node {
	var types []*graph.Node
	for _, t := range s.types[name] {
		if path.Dir(t.FilePath) == dir {
			types = append(types, t)
		}
	}
	return types
}

// typeNear returns the type that the resolver takes for a bare name in dir.
func (s *goShadowSearch) typeNear(dir, name string) *graph.Node {
	s.loadTypes(name)
	types := s.typesInDir(dir, name)
	if len(types) == 0 {
		types = s.types[name]
	}
	if len(types) != 1 {
		return nil
	}
	return types[0]
}

// isEmbedding reports whether e gives a type the methods of another one. An
// alias counts for a reread only, because the resolver does not follow it.
func (s *goShadowSearch) isEmbedding(e *graph.Edge) bool {
	return e != nil && (e.Kind == graph.EdgeComposes || s.reread && e.Kind == graph.EdgeAliases)
}

func (s *goShadowSearch) embeds(t *graph.Node) []goEmbedded {
	embedded, read := s.embedded[t.ID]
	if !read {
		for _, e := range s.g.GetOutEdges(t.ID) {
			if s.isEmbedding(e) {
				embedded = append(embedded, s.embeddedBy(t, e))
			}
		}
		s.embedded[t.ID] = embedded
	}
	return embedded
}

// embeddedBy reads what e, an embedding edge of t, stands for. The edge is bound
// by the bare name, so the type of the embedded field decides: the edge of
// `type Server struct{ *http.Server }` points back at its own type. A save takes
// the type only when the resolver, which follows the edge, gets the same one.
func (s *goShadowSearch) embeddedBy(t *graph.Node, e *graph.Edge) goEmbedded {
	name := closureBareName(e.To)
	s.loadTypes(name)
	embedded := s.embeddedField(t, name)
	if s.reread {
		return embedded
	}
	bound := s.g.GetNode(e.To)
	if graph.IsUnresolvedTarget(e.To) {
		bound = s.typeNear(path.Dir(t.FilePath), name)
	}
	if bound == nil || !hasNode(embedded.types, bound) {
		return goEmbedded{}
	}
	return goEmbedded{types: []*graph.Node{bound}}
}

func (s *goShadowSearch) embeddedField(t *graph.Node, name string) goEmbedded {
	if field := s.g.GetNode(t.ID + "." + name); field != nil && field.Kind == graph.KindField {
		mentions := append(goTypeMentions(stringMeta(field.Meta, "semantic_type"), name, true),
			goTypeMentions(stringMeta(field.Meta, "field_type"), name, false)...)
		for _, m := range mentions {
			// The type check can give a field the type that declares it when
			// both have the same name. An import can rename the package.
			types, known := s.mentioned(m, path.Dir(field.FilePath), name)
			if !hasNode(types, t) && (known || len(types) > 0) {
				return goEmbedded{types, !known || len(types) == 0}
			}
		}
	}
	types := slices.DeleteFunc(slices.Clone(s.types[name]), func(o *graph.Node) bool { return o.ID == t.ID })
	return goEmbedded{types, true}
}

// hidden returns the nodes that references to the method can stand on while
// owner has it from the types it embeds. methods are the Go methods of its name.
func (s *goShadowSearch) hidden(owner *graph.Node, name string, methods []*graph.Node) []string {
	var ids []string
	external, dispatched := false, false
	seen := map[string]struct{}{owner.ID: {}}
	for level := []*graph.Node{owner}; len(level) > 0; {
		var next []*graph.Node
		for _, t := range level {
			for _, embedded := range s.embeds(t) {
				external = external || embedded.external
				for _, parent := range embedded.types {
					if _, dup := seen[parent.ID]; dup {
						continue
					}
					seen[parent.ID] = struct{}{}
					if declared := s.declared(parent, methods, false); len(declared) > 0 {
						ids = append(ids, declared...)
						continue
					}
					dispatched = dispatched || goInterfaceDeclares(parent, name)
					next = append(next, parent)
				}
			}
		}
		level = next
	}
	for _, m := range methods {
		// A call through an embedded interface is bound to a type that
		// implements it.
		if owned := s.owns(m.FilePath); !owned && external || owned && dispatched {
			ids = append(ids, m.ID)
		}
	}
	if s.reread && (external || dispatched) {
		ids = append(ids, closurePlaceholderIDs(s.repo, name)...)
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

// declared returns the ones of methods that t itself declares, with or without
// the added ones.
func (s *goShadowSearch) declared(t *graph.Node, methods []*graph.Node, withAdded bool) []string {
	var ids []string
	for _, m := range methods {
		key, ok := goMethodKeyOf(m)
		if !ok || key.receiver != t.Name || key.dir != path.Dir(t.FilePath) {
			continue
		}
		if _, added := s.added[key]; withAdded || !added {
			ids = append(ids, m.ID)
		}
	}
	return ids
}

// nearest returns the one of methods that t declares or has from the nearest
// type it embeds, or "" when two types are as near.
func (s *goShadowSearch) nearest(t *graph.Node, methods []*graph.Node, withAdded bool) string {
	seen := map[string]struct{}{t.ID: {}}
	for level := []*graph.Node{t}; len(level) > 0; {
		var next []*graph.Node
		var found [][]string
		for _, t := range level {
			if declared := s.declared(t, methods, withAdded); len(declared) > 0 {
				found = append(found, declared)
				continue
			}
			for _, embedded := range s.embeds(t) {
				for _, parent := range embedded.types {
					if _, dup := seen[parent.ID]; !dup {
						seen[parent.ID] = struct{}{}
						next = append(next, parent)
					}
				}
			}
		}
		if len(found) == 1 && len(found[0]) == 1 {
			return found[0][0]
		}
		if len(found) > 0 {
			return ""
		}
		level = next
	}
	return ""
}

// goInterfaceDeclares reports whether t is an interface that lists the method.
// A store hands the list back as []any.
func goInterfaceDeclares(t *graph.Node, method string) bool {
	switch methods := t.Meta["methods"].(type) {
	case []string:
		return slices.Contains(methods, method)
	case []any:
		return slices.Contains(methods, any(method))
	}
	return false
}

// users returns owner and the types that have its method by embedding it.
func (s *goShadowSearch) users(owner *graph.Node, name string, methods []*graph.Node) goShadowUsers {
	users := goShadowUsers{owner.Name: {owner}}
	for level := []*graph.Node{owner}; len(level) > 0; {
		var next []*graph.Node
		for _, t := range level {
			for _, user := range s.embedders(t) {
				_, own := s.added[goMethodKey{path.Dir(user.FilePath), user.Name, name}]
				if own || users.has(user) || len(s.declared(user, methods, true)) > 0 {
					continue
				}
				users[user.Name] = append(users[user.Name], user)
				next = append(next, user)
			}
		}
		level = next
	}
	return users
}

// embedders returns the types that embed t.
func (s *goShadowSearch) embedders(t *graph.Node) []*graph.Node {
	s.loadTypes(t.Name)
	targets := append(closurePlaceholderIDs(s.repo, t.Name), t.ID)
	if s.reread {
		// The edge can be bound to another type of the name.
		for _, twin := range s.types[t.Name] {
			targets = append(targets, twin.ID)
		}
	}
	ids := make(map[string]struct{})
	for _, edges := range s.g.GetInEdgesByNodeIDs(targets) {
		for _, e := range edges {
			if e != nil && s.owns(e.FilePath) && (e.Kind == graph.EdgeComposes || e.Kind == graph.EdgeAliases) {
				ids[e.From] = struct{}{}
			}
		}
	}
	var embedders []*graph.Node
	for _, n := range s.g.GetNodesByIDs(sortedStringKeys(ids)) {
		if n != nil && isGoType(n) && slices.ContainsFunc(s.embeds(n), func(embedded goEmbedded) bool { return hasNode(embedded.types, t) }) {
			embedders = append(embedders, n)
		}
	}
	return embedders
}

// confirm keeps the references whose receiver can have the added method. The
// type recorded for a receiver has no package, so `*http.Server` and a type
// Server that embeds it look the same. The types that the calling function
// names, and those of the variables it uses, tell them apart.
func (s *goShadowSearch) confirm(refs []goShadowedReference) []goShadowedReference {
	callers := make(map[string]struct{})
	for _, ref := range refs {
		if ref.receiver != "" || s.reread {
			callers[ref.edge.From] = struct{}{}
			s.loadTypes(slices.Collect(maps.Keys(ref.users))...)
		}
	}
	if len(callers) == 0 {
		return nil
	}
	out := s.g.GetOutEdgesByNodeIDs(sortedStringKeys(callers))
	ids := maps.Clone(callers)
	for _, edges := range out {
		for _, e := range edges {
			if e != nil {
				ids[e.To] = struct{}{}
			}
		}
	}
	nodes := s.g.GetNodesByIDs(sortedStringKeys(ids))

	type site struct {
		from, to string
		line     int
	}
	siteOf := func(e *graph.Edge) site { return site{e.From, e.To, e.Line} }
	receivers := make(map[site]string)
	var kept []goShadowedReference
	for _, ref := range refs {
		switch {
		case s.reread:
			if isSelfCall(ref.edge) {
				if slices.ContainsFunc(s.typesInDir(path.Dir(ref.edge.FilePath), ref.receiver), ref.users.has) {
					kept = append(kept, ref)
				}
			} else if uses := s.uses(ref, ref.users.has, nodes, out[ref.edge.From]); uses.wanted || ref.receiver != "" && !uses.other {
				kept = append(kept, ref)
			}
		case ref.receiver != "" && s.movesOnSave(ref, nodes, out[ref.edge.From]):
			kept = append(kept, ref)
			receivers[siteOf(ref.edge)] = ref.receiver
		}
	}
	// The type check records a method value as a call too, and a launched call
	// has two edges. Only one of them names the type of the receiver.
	for _, ref := range refs {
		if receiver := receivers[siteOf(ref.edge)]; receiver != "" && ref.receiver == "" {
			ref.receiver = receiver
			kept = append(kept, ref)
		}
	}
	return kept
}

// movesOnSave reports whether the resolver binds ref to the added method, and
// back to the hidden one without it.
func (s *goShadowSearch) movesOnSave(ref goShadowedReference, nodes map[string]*graph.Node, out []*graph.Edge) bool {
	t := s.typeNear(path.Dir(ref.edge.FilePath), ref.receiver)
	if t == nil || !ref.users.has(t) {
		return false
	}
	// The resolver looks for a method of any type of the name first.
	for _, m := range ref.methods {
		if s.owns(m.FilePath) && stringMeta(m.Meta, "receiver") == t.Name && !slices.Contains(s.declared(t, ref.methods, true), m.ID) {
			return false
		}
	}
	if target := s.nearest(t, ref.methods, true); target == "" || target == ref.edge.To {
		return false
	}
	checked := isTypeChecked(ref.edge)
	if checked && s.nearest(t, ref.methods, false) != ref.edge.To {
		return false
	}
	if isSelfCall(ref.edge) {
		return true
	}
	uses := s.uses(ref, func(n *graph.Node) bool { return n.ID == t.ID }, nodes, out)
	return !uses.other && (!checked || uses.wanted && !uses.unknown)
}

// isSelfCall reports whether a method makes the call on its own receiver.
func isSelfCall(e *graph.Edge) bool {
	self, _ := e.Meta["recv_self"].(bool)
	return self
}

func isTypeChecked(e *graph.Edge) bool {
	return e.Origin == graph.OriginLSPResolved || stringMeta(e.Meta, "semantic_source") != ""
}

// goTypeUses says which types of a name a function uses.
type goTypeUses struct {
	// wanted is one of those asked for, other is another one, and unknown is
	// one whose package is not known.
	wanted, other, unknown bool
}

// uses looks for the types that the receiver of ref can have among those that
// its caller names and those of what the caller uses. out are its edges.
func (s *goShadowSearch) uses(ref goShadowedReference, want func(*graph.Node) bool, nodes map[string]*graph.Node, out []*graph.Edge) goTypeUses {
	var uses goTypeUses
	read := func(n *graph.Node, name string) {
		if isGoType(n) {
			uses.wanted = uses.wanted || want(n)
			uses.other = uses.other || n.Name == name && !want(n)
			return
		}
		text, checked := stringMeta(n.Meta, "semantic_type"), true
		if text == "" {
			text, checked = stringMeta(n.Meta, "field_type")+" "+stringMeta(n.Meta, "signature"), false
		}
		for _, m := range goTypeMentions(text, name, checked) {
			found, known := s.mentioned(m, path.Dir(n.FilePath), name)
			wanted := slices.ContainsFunc(found, want)
			uses.wanted = uses.wanted || wanted
			uses.other = uses.other || !wanted && (known || len(found) > 0)
			uses.unknown = uses.unknown || !known
		}
	}
	for name := range ref.users {
		if ref.receiver != "" && ref.receiver != name {
			continue
		}
		if caller := nodes[ref.edge.From]; caller != nil {
			read(caller, name)
		}
		for _, e := range out {
			n := nodes[e.To]
			if n == nil || isGoType(n) && !isTypeChecked(e) {
				continue
			}
			before := uses
			read(n, name)
			if n.Kind == graph.KindFunction || n.Kind == graph.KindMethod || n.Kind == graph.KindField {
				// A receiver with a recorded type is a variable or a literal,
				// so another type here is not its own.
				uses.other, uses.unknown = before.other, before.unknown
			}
		}
	}
	return uses
}

// goTypeMention is the package in front of a type name: its import path when
// the type check wrote it, else the name the source uses.
type goTypeMention struct {
	pkg     string
	checked bool
}

// goTypeMentions returns where a Go type names a type called name.
func goTypeMentions(text, name string, checked bool) []goTypeMention {
	var mentions []goTypeMention
	for end := 0; name != ""; {
		start := strings.Index(text[end:], name)
		if start < 0 {
			break
		}
		start += end
		end = start + len(name)
		before, after := text[:start], text[end:]
		if before != "" && isGoIdentByte(before[len(before)-1]) ||
			after != "" && (isGoIdentByte(after[0]) || strings.IndexByte("/.-", after[0]) >= 0) {
			continue // part of a longer name, or of an import path
		}
		m := goTypeMention{checked: checked}
		if pkg, qualified := strings.CutSuffix(before, "."); qualified {
			m.pkg = strings.TrimLeft(pkg[strings.LastIndexAny(pkg, " *()[]{},;")+1:], ".")
		}
		mentions = append(mentions, m)
	}
	return mentions
}

func isGoIdentByte(b byte) bool {
	return b == '_' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= 0x80
}

// mentioned returns the repository's types that a mention in a file of dir can
// stand for. known is false when it can also be a type of another module.
func (s *goShadowSearch) mentioned(m goTypeMention, dir, name string) (types []*graph.Node, known bool) {
	if m.pkg == "" {
		return s.typesInDir(dir, name), true
	}
	for _, t := range s.types[name] {
		rel, _ := builderRelPath(s.repo, t.FilePath)
		rel = path.Dir(rel)
		if m.checked && s.packageOf(rel) == m.pkg ||
			!m.checked && path.Dir(t.FilePath) != dir && (stringMeta(t.Meta, graph.MetaGoPackage) == m.pkg || path.Base(rel) == m.pkg) {
			types = append(types, t)
		}
	}
	return types, m.checked
}

// packageOf returns the import path of a repository-relative directory, from
// the nearest go.mod above it.
func (s *goShadowSearch) packageOf(dir string) string {
	pkg, read := s.packages[dir]
	if !read {
		pkg = s.module(dir)
		if pkg == "" && dir != "." {
			if parent := s.packageOf(path.Dir(dir)); parent != "" {
				pkg = parent + "/" + path.Base(dir)
			}
		}
		s.packages[dir] = pkg
	}
	return pkg
}

// parkShadowedGoCalls parks the references that move to a method added to a
// type which had it from an embedded one, and returns their files to resolve.
// The others stay where the type check left them until the next index.
func (idx *Indexer) parkShadowedGoCalls(prior, fresh []*graph.Node, batch *reparsePendingEnrichmentBatch) []string {
	added := addedGoMethods(prior, fresh)
	if len(added) == 0 {
		return nil
	}
	search := goShadowSearch{
		ctx: context.Background(), g: idx.graph, repo: idx.repoPrefix,
		module: func(dir string) string { return readGoModModule(filepath.Join(idx.rootPath, filepath.FromSlash(dir))) },
	}
	refs, err := search.references(added)
	if err != nil {
		idx.logger.Debug("indexer: shadowed method lookup failed", zap.Error(err))
		return nil
	}
	var files []string
	var moves []graph.EdgeReindex
	parked := make(map[graph.EdgeIdentity]struct{}, len(refs))
	for _, ref := range refs {
		e, old := ref.edge, ref.edge.To
		// Two methods added at once can hide the same one.
		if _, dup := parked[graph.EdgeIdentityFor(e)]; dup || graph.IsUnresolvedTarget(old) {
			continue
		}
		parked[graph.EdgeIdentityFor(e)] = struct{}{}
		graph.StashRestubProvenance(e)
		e.Meta["receiver_type"] = ref.receiver
		e.To = graph.UnresolvedMarker + "*." + ref.methods[0].Name
		moves = append(moves, graph.EdgeReindex{Edge: e, OldTo: old})
		files = append(files, e.FilePath)
	}
	batch.recordDropped(idx.applyParkingReindexes(moves))
	return appendUniqueSorted(nil, files...)
}
