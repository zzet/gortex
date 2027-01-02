package graph

import (
	"slices"
	"strings"
)

// Nodes of packages that aren't indexed.
//
// A call into such a package lands on one node for the whole package
// ("external-call::dep::<path>"). In Go, the function it names also gets a node
// ("dep::<path>::<name>") with a member_of edge to the package's module
// ("module::go:<path>"). A whole index has them only while something uses the
// package.

const externalCallIDPrefix = "external-call::"

// ExternalPackageCallNode returns the node that calls into the package of id
// land on: id itself, or for a Go symbol the node of its package. It is false
// for any other id.
func ExternalPackageCallNode(id string) (string, bool) {
	if strings.HasPrefix(id, externalCallIDPrefix) {
		return id, true
	}
	if !strings.HasPrefix(id, "dep::") {
		return "", false
	}
	cut := strings.LastIndex(id, "::")
	if cut <= len("dep::") || cut+2 == len(id) {
		return "", false
	}
	return externalCallIDPrefix + id[:cut], true
}

// RetirableExternalPackageNodes returns, sorted, the nodes that the packages
// behind calls (ExternalPackageCallNode) leave unused. gone reports an edge the
// caller is removing anyway (nil: none).
//
// While any call still lands on the package, all of its nodes stay: calls that
// share a line share one edge, which names only one of their functions.
func RetirableExternalPackageNodes(r Reader, calls []string, gone func(*Edge) bool) []string {
	if len(calls) == 0 {
		return nil
	}
	live := func(edges []*Edge, own func(*Edge) bool) bool {
		for _, e := range edges {
			if e != nil && (gone == nil || !gone(e)) && (own == nil || !own(e)) {
				return true
			}
		}
		return false
	}
	var ids, modules []string
	callsIn, callsOut := r.GetInEdgesByNodeIDs(calls), r.GetOutEdgesByNodeIDs(calls)
	symbolPrefix := make(map[string]string)
	for _, id := range calls {
		if live(callsIn[id], nil) || live(callsOut[id], nil) {
			continue
		}
		ids = append(ids, id)
		if target := strings.TrimPrefix(id, externalCallIDPrefix); strings.HasPrefix(target, "dep::") {
			module := StubID("", StubKindModule, "go:"+strings.TrimPrefix(target, "dep::"))
			modules = append(modules, module)
			symbolPrefix[module] = target + "::"
		}
	}
	members := r.GetInEdgesByNodeIDs(modules)
	var symbols []string
	for _, module := range modules {
		for _, e := range members[module] {
			if e != nil && e.Kind == EdgeMemberOf && strings.HasPrefix(e.From, symbolPrefix[module]) {
				symbols = append(symbols, e.From)
			}
		}
	}
	symbolsIn, symbolsOut := r.GetInEdgesByNodeIDs(symbols), r.GetOutEdgesByNodeIDs(symbols)
	modulesOut := r.GetOutEdgesByNodeIDs(modules)
	retired := make(map[string]bool, len(symbols))
	for _, module := range modules {
		own := func(e *Edge) bool { return e.Kind == EdgeMemberOf && e.To == module }
		for _, e := range members[module] {
			if e != nil && strings.HasPrefix(e.From, symbolPrefix[module]) &&
				!live(symbolsIn[e.From], nil) && !live(symbolsOut[e.From], own) {
				retired[e.From] = true
			}
		}
		if !live(modulesOut[module], nil) && !live(members[module], func(e *Edge) bool { return retired[e.From] && own(e) }) {
			ids = append(ids, module)
		}
	}
	for id := range retired {
		ids = append(ids, id)
	}
	nodes := r.GetNodesByIDs(ids)
	ids = slices.DeleteFunc(ids, func(id string) bool { return nodes[id] == nil })
	slices.Sort(ids)
	return ids
}
