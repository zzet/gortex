package mcp

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

// C++ splits a method between an in-class declaration and an out-of-line
// definition, and the extractor makes only the definition a node: the
// declaration `void Tick(float Dt) override;` in the header is not in the
// graph at all. A rename that rewrote the definition and its usages left the
// header untouched, and the result fails with "out-of-line definition does not
// match any declaration".
//
// A virtual method adds a second constraint. Renaming one override alone
// leaves an `override` that overrides nothing, and renaming the base alone
// silently stops dispatching to every override. The only rename that still
// compiles covers the whole override family: every member's definition, its
// in-class declaration and its usages. When any part of that cannot be found
// the rename is refused rather than offered half done.
//
// Known limit: the extractor makes an out-of-line definition of a lower-case
// class (void my_class::run()) a free function, not a method, so none of this
// runs for it and its declaration in the header is still not renamed.

// cppRenameSite is one extra line a C++ method rename has to rewrite.
type cppRenameSite struct {
	file   string
	line   int
	reason string
}

// cppRenamePlan is what a C++ method rename covers beyond the target's own
// definition: the other family members (whose usages are renamed too) and the
// definition and declaration lines the graph has no edge for.
type cppRenamePlan struct {
	members []*graph.Node
	sites   []cppRenameSite
}

// isCppMethodNode reports whether n is a C++ method whose rename needs the
// declaration and override-family handling. Constructors and destructors are
// renamed with their class, never on their own.
func isCppMethodNode(n *graph.Node) bool {
	if n == nil || n.Kind != graph.KindMethod || n.Language != "cpp" {
		return false
	}
	if strings.HasPrefix(n.Name, "~") {
		return false
	}
	recv, _ := n.Meta["receiver"].(string)
	return recv == "" || recv != n.Name
}

// planCppMethodRename collects the override family of node and, for every
// member, the definition and in-class declaration lines a rename must also
// rewrite. A non-empty refusal means the rename cannot be made complete and
// must not be offered.
func (s *Server) planCppMethodRename(ctx context.Context, eng *query.Engine, node *graph.Node, resolvePath func(string) string) (*cppRenamePlan, string) {
	lines := map[string][]string{}
	readLines := func(graphPath string) []string {
		if ls, ok := lines[graphPath]; ok {
			return ls
		}
		var ls []string
		if abs := resolvePath(graphPath); abs != "" {
			if content, err := s.readFileWithinRepo(ctx, abs); err == nil {
				ls = strings.Split(string(content), "\n")
			}
		}
		lines[graphPath] = ls
		return ls
	}
	w := &cppFamilyWalk{eng: eng, readLines: readLines, resolvePath: resolvePath,
		decls: map[string]cppDeclaration{}, virtuals: map[string]bool{}}
	family, refusal := w.family(node)
	if refusal != "" {
		return nil, refusal
	}
	plan := &cppRenamePlan{}
	for _, m := range family {
		if m.ID != node.ID {
			plan.members = append(plan.members, m)
			plan.sites = append(plan.sites, cppRenameSite{file: m.FilePath, line: m.StartLine, reason: "override family definition"})
		}
		decl, refusal := w.decl(m)
		if refusal != "" {
			return nil, refusal
		}
		if decl.line != m.StartLine || decl.file != m.FilePath {
			plan.sites = append(plan.sites, cppRenameSite{file: decl.file, line: decl.line, reason: "declaration"})
		}
		// A declaration that overrides something whose method is not in the
		// family means the base lives outside the graph (an engine or
		// library class): renaming only the repository side breaks the
		// override.
		if decl.overrides() && len(eng.FindOverridden(m.ID)) == 0 {
			return nil, fmt.Sprintf("%s is declared override at %s:%d but the method it overrides is not in the graph, so the rename cannot cover the whole override family", m.ID, decl.file, decl.line)
		}
		// Without a language server the graph has no overrides edges for
		// C++, so a virtual method can look like a family of one. If its
		// class has subclasses, their overrides would be left behind.
		if len(family) == 1 && hasIdentifier(decl.prefix, "virtual") {
			if owner, _ := cppOwningClass(eng, m, w.readLines); owner != nil {
				if sub := cppSubclass(eng, owner); sub != nil {
					return nil, fmt.Sprintf("%s is virtual and %s derives from %s, but the graph has no override edges to rename the overrides with it", m.ID, sub.ID, owner.Name)
				}
			}
		}
	}
	return plan, ""
}

func (s *Server) cppMethodsNamed(ctx context.Context, name string) []*graph.Node {
	var out []*graph.Node
	for _, n := range s.readerFor(ctx).FindNodesByName(name) {
		if isCppMethodNode(n) {
			out = append(out, n)
		}
	}
	return out
}

// cppSubclass returns one class the graph shows deriving from owner, or nil.
// A base clause is an extends edge once a language server has run, and a
// references edge on the class head line from the parser alone.
func cppSubclass(eng *query.Engine, owner *graph.Node) *graph.Node {
	for _, e := range eng.GetInEdges(owner.ID) {
		if e.Kind != graph.EdgeExtends && e.Kind != graph.EdgeReferences {
			continue
		}
		sub := eng.GetSymbol(e.From)
		if sub == nil || sub.Kind != graph.KindType || sub.ID == owner.ID {
			continue
		}
		if parent, _ := sub.Meta["scope_parent"].(string); e.Kind == graph.EdgeExtends || e.Line == sub.StartLine || parent == owner.Name {
			return sub
		}
	}
	return nil
}

// cppFamilyWalk collects an override family, reading each member's
// declaration once.
type cppFamilyWalk struct {
	eng         *query.Engine
	readLines   func(string) []string
	resolvePath func(string) string
	decls       map[string]cppDeclaration
	virtuals    map[string]bool
}

// decl returns the in-class declaration of m (see cppMethodDeclaration).
func (w *cppFamilyWalk) decl(m *graph.Node) (cppDeclaration, string) {
	if d, ok := w.decls[m.ID]; ok {
		return d, ""
	}
	if m.FilePath == "" || m.StartLine <= 0 || w.resolvePath(m.FilePath) == "" {
		return cppDeclaration{}, fmt.Sprintf("override family member %s has no source location in the indexed repositories", m.ID)
	}
	d, refusal := cppMethodDeclaration(w.eng, m, w.readLines)
	if refusal != "" {
		return cppDeclaration{}, refusal
	}
	w.decls[m.ID] = d
	return d, ""
}

// virtual reports whether m is a virtual method: its declaration says
// virtual, override or final, or it overrides a virtual method. The last case
// covers an override written without any of those keywords, which C++ makes
// virtual all the same.
func (w *cppFamilyWalk) virtual(m *graph.Node) (bool, string) {
	if v, ok := w.virtuals[m.ID]; ok {
		return v, ""
	}
	w.virtuals[m.ID] = false // an overrides cycle ends here
	d, refusal := w.decl(m)
	if refusal != "" {
		return false, refusal
	}
	if d.virtual() {
		w.virtuals[m.ID] = true
		return true, ""
	}
	for _, e := range w.eng.GetOutEdges(m.ID) {
		if e.Kind != graph.EdgeOverrides {
			continue
		}
		base := w.eng.GetSymbol(e.To)
		if base == nil || base.Name != m.Name {
			continue
		}
		v, refusal := w.virtual(base)
		if refusal != "" {
			return false, refusal
		}
		if v {
			w.virtuals[m.ID] = true
			return true, ""
		}
	}
	return false, ""
}

// family returns node plus every method reachable from it over overrides
// edges in either direction, sorted by ID.
//
// Not every overrides edge comes from the compiler. Without the native clangd
// override pass, the type-hierarchy fallback and the generic override
// inference link a method to a same-named method of a base class whether or
// not that one is virtual. An edge is followed only when it is a real
// override: the base method is virtual, or the derived declaration says
// override or final. Any other edge links a method that hides its namesake,
// and the rename is refused: renaming both renames a method the user did not
// ask for, and renaming the target alone is not safe either, because the
// parser binds a qualified Base::Name() call in the target's body to the
// target itself, so that call would be rewritten to a name the base does not
// have.
func (w *cppFamilyWalk) family(node *graph.Node) ([]*graph.Node, string) {
	seen := map[string]*graph.Node{node.ID: node}
	queue := []*graph.Node{node}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		type link struct {
			other        string
			curIsDerived bool
		}
		var next []link
		for _, e := range w.eng.GetOutEdges(cur.ID) {
			if e.Kind == graph.EdgeOverrides {
				next = append(next, link{e.To, true})
			}
		}
		for _, e := range w.eng.GetInEdges(cur.ID) {
			if e.Kind == graph.EdgeOverrides {
				next = append(next, link{e.From, false})
			}
		}
		for _, l := range next {
			if _, ok := seen[l.other]; ok {
				continue
			}
			m := w.eng.GetSymbol(l.other)
			if m == nil {
				return nil, fmt.Sprintf("override family member %s of %s is not in the graph", l.other, node.ID)
			}
			if m.Name != node.Name {
				return nil, fmt.Sprintf("override family member %s is named %q, not %q", m.ID, m.Name, node.Name)
			}
			derived, base := m, cur
			if l.curIsDerived {
				derived, base = cur, m
			}
			if refusal := w.checkOverride(derived, base); refusal != "" {
				return nil, refusal
			}
			seen[m.ID] = m
			queue = append(queue, m)
		}
	}
	family := make([]*graph.Node, 0, len(seen))
	for _, m := range seen {
		family = append(family, m)
	}
	sort.Slice(family, func(i, j int) bool { return family[i].ID < family[j].ID })
	return family, ""
}

// checkOverride returns a refusal unless derived really overrides base.
func (w *cppFamilyWalk) checkOverride(derived, base *graph.Node) string {
	d, refusal := w.decl(derived)
	if refusal != "" {
		return refusal
	}
	if d.overrides() {
		return ""
	}
	v, refusal := w.virtual(base)
	if refusal != "" {
		return refusal
	}
	if v {
		return ""
	}
	return fmt.Sprintf("%s only hides %s, which is not virtual, but the graph links them as an override; renaming both would rename a method that was not asked for, and renaming one alone can rewrite a qualified call to the other", derived.ID, base.ID)
}

// cppDeclaration is where a method is declared in its class, with the code
// of that declaration (see cppDeclHit).
type cppDeclaration struct {
	file string
	cppDeclHit
}

// cppMethodDeclaration returns the declaration of m inside its class. A method
// defined inside the class body is its own declaration. An out-of-line
// definition is matched to the single declaration in the class body that names
// the method and opens a parameter list; none, or more than one (overloads),
// is a refusal, since picking one would be a guess.
func cppMethodDeclaration(eng *query.Engine, m *graph.Node, readLines func(string) []string) (cppDeclaration, string) {
	owner, refusal := cppOwningClass(eng, m, readLines)
	if refusal != "" {
		return cppDeclaration{}, refusal
	}
	if owner == nil {
		// Not a class member as far as the graph knows: nothing to declare,
		// and the definition line is all there is to read.
		text := ""
		if ls := readLines(m.FilePath); m.StartLine >= 1 && m.StartLine <= len(ls) {
			text = ls[m.StartLine-1]
		}
		return cppDeclaration{file: m.FilePath, cppDeclHit: cppDeclHit{line: m.StartLine, prefix: text, suffix: text}}, ""
	}
	found := cppClassBodyDeclarations(readLines(owner.FilePath), owner.StartLine, owner.EndLine, m.Name)
	if owner.FilePath == m.FilePath && owner.StartLine <= m.StartLine && m.StartLine <= owner.EndLine {
		// Defined in the class body. The definition stays the edit site; the
		// declaration text is read for its virtual and override keywords.
		decl := cppDeclaration{file: m.FilePath, cppDeclHit: cppDeclHit{line: m.StartLine}}
		for _, h := range found {
			if h.line >= m.StartLine && (h.line <= m.EndLine || m.EndLine < m.StartLine) {
				decl.prefix, decl.suffix = h.prefix, h.suffix
				break
			}
		}
		return decl, ""
	}
	switch len(found) {
	case 1:
		return cppDeclaration{file: owner.FilePath, cppDeclHit: found[0]}, ""
	case 0:
		return cppDeclaration{}, fmt.Sprintf("cannot find the declaration of %s in class %s (%s:%d-%d)", m.ID, owner.Name, owner.FilePath, owner.StartLine, owner.EndLine)
	default:
		lines := make([]int, len(found))
		for i, h := range found {
			lines[i] = h.line
		}
		return cppDeclaration{}, fmt.Sprintf("class %s declares %s on %d lines (%s:%v); an overloaded method cannot be renamed one declaration at a time", owner.Name, m.Name, len(found), owner.FilePath, lines)
	}
}

// cppOwningClass returns the class node m belongs to, or nil when m names no
// receiver. Out-of-line definitions carry the class name in Meta["receiver"]
// and have no member_of edge when the class lives in another file, so the
// class is found by name in the same repository; a reference edge from m to
// one of several same-named classes breaks the tie. A forward declaration
// (class Hero; in another header) is a type node too, but has no body to
// declare anything in, so it is never a candidate.
func cppOwningClass(eng *query.Engine, m *graph.Node, readLines func(string) []string) (*graph.Node, string) {
	for _, e := range eng.GetOutEdges(m.ID) {
		if e.Kind == graph.EdgeMemberOf {
			if owner := eng.GetSymbol(e.To); owner != nil {
				return owner, ""
			}
		}
	}
	recv, _ := m.Meta["receiver"].(string)
	if recv == "" {
		return nil, ""
	}
	var candidates []*graph.Node
	for _, n := range eng.FindSymbols(recv, graph.KindType) {
		if n.RepoPrefix == m.RepoPrefix && n.Language == m.Language && n.StartLine > 0 && cppHasClassBody(readLines(n.FilePath), n) {
			candidates = append(candidates, n)
		}
	}
	if len(candidates) > 1 {
		referenced := map[string]bool{}
		for _, e := range eng.GetOutEdges(m.ID) {
			if e.Kind == graph.EdgeReferences {
				referenced[e.To] = true
			}
		}
		var picked []*graph.Node
		for _, c := range candidates {
			if referenced[c.ID] {
				picked = append(picked, c)
			}
		}
		candidates = picked
	}
	switch len(candidates) {
	case 1:
		return candidates[0], ""
	case 0:
		return nil, fmt.Sprintf("cannot find class %s that declares %s, so its declaration cannot be renamed", recv, m.ID)
	default:
		return nil, fmt.Sprintf("class %s that declares %s is ambiguous (%d classes of that name)", recv, m.ID, len(candidates))
	}
}

// cppDeclHit is one member declaration found in a class body: the line that
// names the method, and the code of the whole declaration around the name.
// prefix runs from the end of the previous member up to the name, so it holds
// `virtual` even on an earlier line; suffix runs from the name to the `;` or
// `{` that ends the declaration, so it holds `override` and `final` even when
// the parameter list wraps onto later lines. Comments and literals are left
// out of both.
type cppDeclHit struct {
	line           int
	prefix, suffix string
}

// virtual reports whether the declaration makes the method virtual: it says
// `virtual`, or it says `override` or `final`, which only a virtual method can.
func (h cppDeclHit) virtual() bool {
	return hasIdentifier(h.prefix, "virtual") || h.overrides()
}

// overrides reports whether the declaration says `override` or `final`.
func (h cppDeclHit) overrides() bool {
	return hasIdentifier(h.suffix, "override", "final")
}

// cppHasClassBody reports whether the source of type node n opens a body. A
// forward declaration spans only `class Hero`.
func cppHasClassBody(ls []string, n *graph.Node) bool {
	for line := n.StartLine; line <= max(n.EndLine, n.StartLine) && line <= len(ls); line++ {
		if strings.Contains(ls[line-1], "{") {
			return true
		}
	}
	return false
}

// cppClassBodyDeclarations returns the declarations in a class's range where
// name opens a parameter list directly in the class body (brace depth 1,
// outside any parentheses), as a member declaration does. A call from an
// inline member body or a namesake in a nested class sits deeper, and
// comments and literals are skipped, so neither is taken for an overload.
func cppClassBodyDeclarations(ls []string, start, end int, name string) []cppDeclHit {
	var (
		found     []cppDeclHit
		depth     int
		parens    int
		inComment bool
		code      strings.Builder // code of the current member so far
		hit       *cppDeclHit     // a declaration whose end is not reached yet
		hitParens int
	)
	finish := func() {
		hit.suffix = code.String()
		found = append(found, *hit)
		hit = nil
		code.Reset()
	}
	for line := start; line <= end && line <= len(ls); line++ {
		text := ls[line-1]
		for i := 0; i < len(text); i++ {
			rest := text[i:]
			switch {
			case inComment:
				if strings.HasPrefix(rest, "*/") {
					inComment = false
					i++
				}
				continue
			case strings.HasPrefix(rest, "//"):
				i = len(text)
				continue
			case strings.HasPrefix(rest, "/*"):
				inComment = true
				i++
				code.WriteByte(' ')
				continue
			case text[i] == '"' || text[i] == '\'':
				quote := text[i]
				for i++; i < len(text) && text[i] != quote; i++ {
					if text[i] == '\\' {
						i++
					}
				}
				code.WriteByte(' ')
				continue
			}
			c := text[i]
			if hit != nil {
				// Inside a declaration: it ends at the first `;` or `{`
				// outside its parentheses, so a default argument such as
				// `= {}` does not end it early.
				switch {
				case c == '(':
					hitParens++
				case c == ')':
					hitParens--
				case hitParens <= 0 && (c == ';' || c == '{'):
					finish()
					if c == '{' {
						depth++
					}
					continue
				}
				code.WriteByte(c)
				continue
			}
			switch {
			case c == '{':
				depth++
				parens = 0
				code.Reset()
				continue
			case c == '}':
				depth--
				parens = 0
				code.Reset()
				continue
			case c == ';':
				parens = 0
				code.Reset()
				continue
			case c == '(':
				parens++
			case c == ')':
				parens--
			case depth == 1 && parens == 0 && strings.HasPrefix(rest, name) && identifierBoundary(text, i, i+len(name)) &&
				strings.HasPrefix(strings.TrimLeft(text[i+len(name):], " \t"), "("):
				if n := len(found); n == 0 || found[n-1].line != line {
					hit = &cppDeclHit{line: line, prefix: code.String()}
					hitParens = 0
					code.Reset()
					i += len(name) - 1
					continue
				}
			}
			code.WriteByte(c)
		}
		code.WriteByte(' ')
	}
	if hit != nil {
		finish()
	}
	return found
}

// hasIdentifier reports whether line contains any of words as a whole
// identifier.
func hasIdentifier(line string, words ...string) bool {
	for _, w := range words {
		if indexIdentifier(line, w, 0) >= 0 {
			return true
		}
	}
	return false
}
