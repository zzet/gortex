package graph

import (
	"slices"
	"strings"
)

// Go stdlib stubs and their module.
//
// The resolver's Go external attribution gives every referenced stdlib symbol
// stub ("<repo>::stdlib::<path>::<name>") a member_of edge to its package's
// module stub ("<repo>::module::go:<path>"), recorded at no file. That edge
// belongs to the stub; it is not a reference to it. Once the last edge that
// does reference the symbol is gone, a whole index of the tree has neither the
// symbol nor its membership, and, when no other member is left, no module.

// StdlibStubModule returns the module stub the attribution links a Go stdlib
// symbol stub to, or false when id is not a stdlib symbol stub.
func StdlibStubModule(id string) (string, bool) {
	if !IsStdlibStub(id) {
		return "", false
	}
	rest := StubRest(id)
	cut := strings.LastIndex(rest, "::")
	if cut <= 0 || cut+2 == len(rest) {
		return "", false
	}
	return StubID(StubRepoPrefix(id), StubKindModule, "go:"+rest[:cut]), true
}

// IsStdlibMembership reports whether e is the synthetic member_of edge the
// attribution writes from a Go stdlib symbol stub to its module.
func IsStdlibMembership(e *Edge) bool {
	if e == nil || e.Kind != EdgeMemberOf || e.FilePath != "" || e.Origin != OriginASTResolved {
		return false
	}
	module, ok := StdlibStubModule(e.From)
	return ok && e.To == module
}

// RetirableStdlibStubs returns, sorted, the stdlib symbol stubs among symbols
// that nothing references any more, and each module they leave without a
// member. in and out are the symbols' complete adjacency in r; gone reports an
// edge the caller is removing anyway (nil: none).
//
// A symbol is retirable when every edge into or out of it is gone, apart from
// its own membership. Its module is retirable when every edge into or out of
// it is gone or a membership of a retired symbol. Any other edge — a call from
// another file or repository, an import, a dataflow row, a binding still
// waiting on the resolver — keeps both.
func RetirableStdlibStubs(r Reader, symbols []string, in, out map[string][]*Edge, gone func(*Edge) bool) []string {
	isGone := func(e *Edge) bool { return e == nil || (gone != nil && gone(e)) }
	retired := make(map[string]bool)
	var modules []string
symbols:
	for _, id := range symbols {
		module, ok := StdlibStubModule(id)
		if !ok || retired[id] {
			continue
		}
		for _, e := range in[id] {
			if !isGone(e) {
				continue symbols
			}
		}
		for _, e := range out[id] {
			if !isGone(e) && (e.From != id || !IsStdlibMembership(e)) {
				continue symbols
			}
		}
		retired[id] = true
		modules = append(modules, module)
	}
	if len(retired) == 0 {
		return nil
	}
	ids := make([]string, 0, len(retired)+len(modules))
	for id := range retired {
		ids = append(ids, id)
	}
	slices.Sort(modules)
	modules = slices.Compact(modules)
	nodes := r.GetNodesByIDs(modules)
	present := modules[:0]
	for _, id := range modules {
		if n := nodes[id]; n != nil && n.FilePath == "" && n.Kind == KindModule {
			present = append(present, id)
		}
	}
	if len(present) > 0 {
		moduleIn, moduleOut := r.GetInEdgesByNodeIDs(present), r.GetOutEdgesByNodeIDs(present)
	modules:
		for _, id := range present {
			for _, e := range moduleOut[id] {
				if !isGone(e) {
					continue modules
				}
			}
			for _, e := range moduleIn[id] {
				if !isGone(e) && (!retired[e.From] || !IsStdlibMembership(e)) {
					continue modules
				}
			}
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}
