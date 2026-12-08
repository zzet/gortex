package scip

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/semantic"
)

// C and C++ indexes (scip-clang) differ from the other SCIP indexers the
// importer reads in four ways, and each one matters for the graph:
//
//   - A symbol is "cxx . . $ " followed by its descriptors: namespaces end
//     "/", types "#", methods "(<hash>)." where the hash tells overloads apart,
//     macros "!". There is no package, and the method suffix carries no
//     parameter names, so the generic name extraction reads "Foo(1a2b" for
//     "Foo(1a2b).".
//   - Every file is a symbol of its own, "`<file>/path`/", defined on line 1
//     and referenced from each #include line. It names no graph node.
//   - A class lists every ancestor, not only its direct bases, as an
//     implementation relationship, and an overriding method lists the method
//     it overrides. Both are inheritance, recorded in the graph as "extends"
//     between types and "overrides" between methods, never as "implements".
//   - A method is defined where its body is, which for a class in a header is
//     usually a .cpp file that may not be in the compilation database at all:
//     an engine or SDK the project only includes. Its symbol then has no
//     definition anywhere in the index, so nothing maps it to a graph node,
//     although the graph may hold that definition from another tracked
//     repository.

const cxxSymbolPrefix = "cxx "

// isCxxSymbol reports whether a symbol comes from a C or C++ indexer.
func isCxxSymbol(symbol string) bool {
	return strings.HasPrefix(symbol, cxxSymbolPrefix)
}

// scipDescriptor is one descriptor of a symbol: its name and the suffix
// character that says what it names: '/' namespace, '#' type, '.' term,
// ':' meta, '!' macro, '(' method (disambiguator holds the text between its
// parentheses), ')' parameter, ']' type parameter.
type scipDescriptor struct {
	name          string
	suffix        byte
	disambiguator string
}

// parseSCIPDescriptors splits the descriptor part of a symbol, the text after
// the scheme, manager, package name and version, following the SCIP symbol
// grammar. A name in backticks may hold any character, with a doubled
// backtick for a literal one. It reports false for a symbol it cannot read in
// full, and for a local symbol, which has no descriptors.
func parseSCIPDescriptors(symbol string) ([]scipDescriptor, bool) {
	if strings.HasPrefix(symbol, "local ") {
		return nil, false
	}
	rest := symbol
	// Scheme, manager, package name, version: four space-separated fields,
	// each with a doubled space for a literal one.
	for i := 0; i < 4; i++ {
		end := -1
		for j := 0; j < len(rest); j++ {
			if rest[j] != ' ' {
				continue
			}
			if j+1 < len(rest) && rest[j+1] == ' ' {
				j++
				continue
			}
			end = j
			break
		}
		if end < 0 {
			return nil, false
		}
		rest = rest[end+1:]
	}
	var out []scipDescriptor
	for len(rest) > 0 {
		var name string
		if rest[0] == '`' {
			var b strings.Builder
			j := 1
			closed := false
			for j < len(rest) {
				if rest[j] == '`' {
					if j+1 < len(rest) && rest[j+1] == '`' {
						b.WriteByte('`')
						j += 2
						continue
					}
					closed = true
					j++
					break
				}
				b.WriteByte(rest[j])
				j++
			}
			if !closed {
				return nil, false
			}
			name, rest = b.String(), rest[j:]
		} else if rest[0] == '(' || rest[0] == '[' {
			// A parameter "(name)" or a type parameter "[name]".
			closer := byte(')')
			if rest[0] == '[' {
				closer = ']'
			}
			end := strings.IndexByte(rest, closer)
			if end < 0 {
				return nil, false
			}
			out = append(out, scipDescriptor{name: strings.Trim(rest[1:end], "`"), suffix: closer})
			rest = rest[end+1:]
			continue
		} else {
			j := 0
			for j < len(rest) && isSCIPIdentifierChar(rest[j]) {
				j++
			}
			if j == 0 {
				return nil, false
			}
			name, rest = rest[:j], rest[j:]
		}
		if len(rest) == 0 {
			return nil, false
		}
		switch rest[0] {
		case '/', '#', '.', ':', '!':
			out = append(out, scipDescriptor{name: name, suffix: rest[0]})
			rest = rest[1:]
		case '(':
			end := strings.IndexByte(rest, ')')
			if end < 0 || end+1 >= len(rest) || rest[end+1] != '.' {
				return nil, false
			}
			out = append(out, scipDescriptor{name: name, suffix: '(', disambiguator: rest[1:end]})
			rest = rest[end+2:]
		case '[':
			// A type parameter of the preceding descriptor follows the name
			// directly only in malformed input.
			return nil, false
		default:
			return nil, false
		}
	}
	return out, len(out) > 0
}

func isSCIPIdentifierChar(c byte) bool {
	return c == '_' || c == '+' || c == '-' || c == '$' ||
		(c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

// cxxSymbol is what a C or C++ symbol says about the declaration it names.
type cxxSymbol struct {
	namespace string // "a::b" for descriptors "a/b/"
	owner     string // innermost enclosing type, "" for a namespace-scope name
	name      string
	suffix    byte
}

// parseCxxSymbol reads a scip-clang symbol. It reports false for a symbol
// that names no graph node: a local, a file, an anonymous entity, and one it
// cannot parse.
func parseCxxSymbol(symbol string) (cxxSymbol, bool) {
	if !isCxxSymbol(symbol) {
		return cxxSymbol{}, false
	}
	descriptors, ok := parseSCIPDescriptors(symbol)
	if !ok {
		return cxxSymbol{}, false
	}
	var namespaces []string
	var owner string
	for i, d := range descriptors {
		if i == len(descriptors)-1 {
			break
		}
		switch d.suffix {
		case '/':
			if strings.HasPrefix(d.name, "<file>") {
				return cxxSymbol{}, false
			}
			if owner != "" {
				// A namespace inside a type cannot be written in C++.
				return cxxSymbol{}, false
			}
			namespaces = append(namespaces, d.name)
		case '#':
			owner = d.name
		default:
			// A member of a function (a local class or variable) or of a
			// parameter: nothing the graph names on its own.
			return cxxSymbol{}, false
		}
	}
	last := descriptors[len(descriptors)-1]
	if last.name == "" || strings.HasPrefix(last.name, "<file>") || strings.HasPrefix(last.name, "$anonymous") ||
		strings.HasPrefix(last.name, "<") {
		return cxxSymbol{}, false
	}
	return cxxSymbol{
		namespace: strings.Join(namespaces, "::"),
		owner:     owner,
		name:      last.name,
		suffix:    last.suffix,
	}, true
}

// isCxxFileSymbol reports whether a symbol names a whole file, the symbol
// scip-clang defines on a file's first line and references from #include.
func isCxxFileSymbol(symbol string) bool {
	return isCxxSymbol(symbol) && strings.Contains(symbol, "`<file>")
}

// isCxxType reports whether a parsed symbol names a type.
func (s cxxSymbol) isType() bool { return s.suffix == '#' }

// isCallable reports whether a parsed symbol names a function or method.
func (s cxxSymbol) isCallable() bool { return s.suffix == '(' }

// cxxNodeMatches reports whether a graph node is the declaration a symbol
// names, by kind, name, enclosing type and namespace. The graph keeps the
// enclosing type of an out-of-line member in Meta["receiver"] and its
// namespace in Meta["scope_ns"]; a node without them is accepted on its ID,
// which ends in "::Owner.name" for a member.
func cxxNodeMatches(n *graph.Node, s cxxSymbol) bool {
	if n == nil || n.Name != s.name || (n.Language != "cpp" && n.Language != "c") {
		return false
	}
	switch {
	case s.isType():
		if n.Kind != graph.KindType && n.Kind != graph.KindInterface {
			return false
		}
	case s.isCallable():
		if s.owner != "" && n.Kind != graph.KindMethod {
			return false
		}
		if s.owner == "" && n.Kind != graph.KindFunction {
			return false
		}
	case s.suffix == '!':
		if n.Kind != graph.KindMacro {
			return false
		}
	case s.suffix == '.':
		switch n.Kind {
		case graph.KindField, graph.KindVariable, graph.KindConstant, graph.KindEnumMember:
		default:
			return false
		}
	default:
		return false
	}
	if s.isCallable() && s.owner != "" {
		receiver, _ := n.Meta["receiver"].(string)
		if receiver == "" {
			id := n.ID
			if i := strings.LastIndex(id, "::"); i >= 0 {
				id = id[i+2:]
			}
			if i := strings.LastIndex(id, "_L"); i > 0 && strings.HasPrefix(id[:i], s.owner+"."+s.name) {
				id = id[:i]
			}
			if id != s.owner+"."+s.name {
				return false
			}
		} else if receiver != s.owner {
			return false
		}
	}
	if s.namespace != "" {
		// A node without scope_ns is accepted on purpose: for types and
		// methods an empty scope_ns means the namespace is unknown, not that
		// the declaration is global. The C++ extractor never stamps it on a
		// struct or an enum, and a method defined out of line after
		// "using namespace ns;" has none either. Requiring a match here
		// would drop most bindings to namespaced engine structs, such as
		// the ones every UE_LOG expands to. Free functions are held to their
		// namespace in resolveCxxExternalSymbols instead.
		if ns, _ := n.Meta["scope_ns"].(string); ns != "" && ns != s.namespace {
			return false
		}
	}
	return true
}

// resolveCxxExternalSymbols maps C and C++ symbols that the index references
// but never defines to the one graph node that holds their declaration,
// looking across every tracked repository. A symbol whose name fits several
// nodes (overloads, the same class name in two namespaces, a class seen
// only through forward declarations, a method of a class name that two
// libraries define) maps to nothing, a free function binds only to a node in
// its own namespace, and a type binds only to a node in its own namespace or
// to one that records none. Type nodes that span a single line are forward
// declarations and are not candidates.
func resolveCxxExternalSymbols(g graph.Store, symbols []string) map[string]*graph.Node {
	parsed := make(map[string]cxxSymbol, len(symbols))
	nameSet := make(map[string]struct{})
	for _, symbol := range symbols {
		s, ok := parseCxxSymbol(symbol)
		if !ok || (!s.isType() && !s.isCallable()) {
			continue
		}
		parsed[symbol] = s
		nameSet[s.name] = struct{}{}
		if s.owner != "" {
			nameSet[s.owner] = struct{}{}
		}
	}
	if len(parsed) == 0 {
		return nil
	}
	names := make([]string, 0, len(nameSet))
	for name := range nameSet {
		names = append(names, name)
	}
	byName := g.FindNodesByNames(names)
	out := make(map[string]*graph.Node, len(parsed))
	for symbol, s := range parsed {
		if s.owner != "" && cxxOwnerAmbiguous(byName[s.owner], s) {
			continue
		}
		var found *graph.Node
		ambiguous := false
		for _, n := range byName[s.name] {
			if !cxxNodeMatches(n, s) {
				continue
			}
			if s.isType() && n.EndLine <= n.StartLine {
				// Deliberate trade-off: a one-line type node is treated as a
				// forward declaration, so a real definition written on one
				// line ("struct FFoo { int32 X; };") is skipped too. Binding
				// a symbol to a forward declaration is the worse mistake.
				continue
			}
			if s.isType() {
				// A type node that records a namespace is in that namespace,
				// so it is not the type that a symbol from another namespace,
				// or from none, names. A node without scope_ns stays a
				// candidate (see cxxNodeMatches). Methods are not held to
				// this: their scope_ns can name the outer class of a nested
				// class.
				if ns, _ := n.Meta["scope_ns"].(string); ns != "" && ns != s.namespace {
					continue
				}
			}
			if s.isCallable() && s.owner == "" {
				// A free function is told apart from its namesakes only by
				// its namespace, so a node in another namespace, or in none
				// when the symbol has one, is not it.
				if ns, _ := n.Meta["scope_ns"].(string); ns != s.namespace {
					continue
				}
			}
			if found != nil && found.ID != n.ID {
				ambiguous = true
				break
			}
			found = n
		}
		if found != nil && !ambiguous {
			out[symbol] = found
		}
	}
	return out
}

// cxxOwnerAmbiguous reports whether the type a member symbol belongs to has
// more than one class definition in the graph, as when two libraries each
// define a TArray. A method node records its class only by name, so a
// unique method name would still bind to whichever library's class the
// graph happens to hold a method node for.
func cxxOwnerAmbiguous(candidates []*graph.Node, s cxxSymbol) bool {
	owner := cxxSymbol{namespace: s.namespace, name: s.owner, suffix: '#'}
	definitions := 0
	for _, n := range candidates {
		// One-line type nodes count as forward declarations here too, with
		// the same trade-off as in resolveCxxExternalSymbols.
		if n.EndLine > n.StartLine && cxxNodeMatches(n, owner) {
			definitions++
		}
	}
	return definitions > 1
}

// directCxxBases keeps, of the types a class lists as implementation
// relationships, the ones no other listed type already derives from: its
// direct bases. scip-clang lists the whole ancestry, and an "extends" edge to
// a grandparent would make every hierarchy answer flat. A listed type whose
// own ancestry the index does not carry is kept.
func directCxxBases(bases []string, ancestry map[string]map[string]struct{}) []string {
	var direct []string
	for _, base := range bases {
		inherited := false
		for _, other := range bases {
			if other == base {
				continue
			}
			if _, ok := ancestry[other][base]; ok {
				inherited = true
				break
			}
		}
		if !inherited {
			direct = append(direct, base)
		}
	}
	return direct
}

// resolveCxxReferencedSymbols adds to symMap the C and C++ symbols the index
// references, or names as a base, but never defines, mapped by
// resolveCxxExternalSymbols to a node of any tracked repository.
func resolveCxxReferencedSymbols(g graph.Store, index *SCIPIndex, defined map[string]struct{}, symMap *semantic.SymbolMap, nodesByID map[string]*graph.Node) {
	seen := make(map[string]struct{})
	var wanted []string
	want := func(symbol string) {
		if !isCxxSymbol(symbol) || isCxxFileSymbol(symbol) {
			return
		}
		if _, ok := defined[symbol]; ok {
			return
		}
		if _, ok := seen[symbol]; ok {
			return
		}
		seen[symbol] = struct{}{}
		if _, ok := symMap.GortexID(symbol); ok {
			return
		}
		wanted = append(wanted, symbol)
	}
	for _, doc := range index.Documents {
		for _, occ := range doc.Occurrences {
			if !occ.IsDefinition() {
				want(occ.Symbol)
			}
		}
		for _, sym := range doc.Symbols {
			for _, rel := range sym.Relationships {
				if rel.IsImplementation {
					want(rel.Symbol)
				}
			}
		}
	}
	for symbol, node := range resolveCxxExternalSymbols(g, wanted) {
		symMap.Add(symbol, node.ID)
		nodesByID[node.ID] = node
	}
}

// declaresOwnMember reports whether symbol names a member of one of the
// container symbols, "ns/Cls#member()." under "ns/Cls#".
func declaresOwnMember(containerSymbols []string, symbol string) bool {
	for _, own := range containerSymbols {
		if len(symbol) > len(own) && strings.HasPrefix(symbol, own) {
			return true
		}
	}
	return false
}

// cxxAncestry maps each C and C++ type symbol to the types it lists as
// implementation relationships, from the documents and from the index's
// external symbols.
func cxxAncestry(index *SCIPIndex) map[string]map[string]struct{} {
	out := make(map[string]map[string]struct{})
	add := func(sym SCIPSymbolInfo) {
		if !isCxxSymbol(sym.Symbol) || !strings.HasSuffix(sym.Symbol, "#") {
			return
		}
		for _, rel := range sym.Relationships {
			if !rel.IsImplementation || !strings.HasSuffix(rel.Symbol, "#") {
				continue
			}
			if out[sym.Symbol] == nil {
				out[sym.Symbol] = make(map[string]struct{})
			}
			out[sym.Symbol][rel.Symbol] = struct{}{}
		}
	}
	for _, doc := range index.Documents {
		for _, sym := range doc.Symbols {
			add(sym)
		}
	}
	for _, sym := range index.ExternalSymbols {
		add(sym)
	}
	return out
}

// implementationTarget is one edge an implementation relationship stands for.
type implementationTarget struct {
	symbol string
	kind   graph.EdgeKind
}

// implementationRelationships turns a symbol's implementation relationships
// into the edges they stand for. Outside C and C++ every one is an
// "implements" edge. In C and C++ a type's relationships are its ancestry and
// become "extends" edges to its direct bases, and a method's are the methods it
// overrides and become "overrides" edges.
func implementationRelationships(sym SCIPSymbolInfo, ancestry map[string]map[string]struct{}) []implementationTarget {
	var out []implementationTarget
	if !isCxxSymbol(sym.Symbol) {
		for _, rel := range sym.Relationships {
			if rel.IsImplementation {
				out = append(out, implementationTarget{symbol: rel.Symbol, kind: graph.EdgeImplements})
			}
		}
		return out
	}
	s, ok := parseCxxSymbol(sym.Symbol)
	if !ok {
		return nil
	}
	switch {
	case s.isType():
		var bases []string
		for _, rel := range sym.Relationships {
			if rel.IsImplementation && strings.HasSuffix(rel.Symbol, "#") {
				bases = append(bases, rel.Symbol)
			}
		}
		for _, base := range directCxxBases(bases, ancestry) {
			out = append(out, implementationTarget{symbol: base, kind: graph.EdgeExtends})
		}
	case s.isCallable():
		for _, rel := range sym.Relationships {
			if rel.IsImplementation && strings.HasSuffix(rel.Symbol, ").") {
				out = append(out, implementationTarget{symbol: rel.Symbol, kind: graph.EdgeOverrides})
			}
		}
	}
	return out
}

// misnamedCxxType reports whether a type node that starts on a type symbol's
// definition line is that type under another name. The C++ extractor can name
// a class after the export macro in front of it ("class GAME_API AHero :
// public ABase, public IFoo" becomes a type "GAME_API"), but the node still
// marks where the class is defined, and the compiler's symbol is the
// authority on what is defined there. A typedef inside the class, such as the
// Super that GENERATED_BODY() declares, is defined on a later line than the
// class node starts on and does not qualify.
func misnamedCxxType(node *graph.Node, s cxxSymbol, line int) bool {
	return s.isType() && (node.Kind == graph.KindType || node.Kind == graph.KindInterface) && node.StartLine == line
}
