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
	family, refusal := cppOverrideFamily(eng, node)
	if refusal != "" {
		return nil, refusal
	}
	plan := &cppRenamePlan{}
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
	lineAt := func(graphPath string, line int) string {
		ls := readLines(graphPath)
		if line < 1 || line > len(ls) {
			return ""
		}
		return strings.TrimSuffix(ls[line-1], "\r")
	}

	for _, m := range family {
		if m.FilePath == "" || m.StartLine <= 0 || resolvePath(m.FilePath) == "" {
			return nil, fmt.Sprintf("override family member %s has no source location in the indexed repositories", m.ID)
		}
		if m.ID != node.ID {
			plan.members = append(plan.members, m)
			plan.sites = append(plan.sites, cppRenameSite{file: m.FilePath, line: m.StartLine, reason: "override family definition"})
		}
		declFile, declLine, refusal := cppMethodDeclaration(eng, m, readLines)
		if refusal != "" {
			return nil, refusal
		}
		if declLine != m.StartLine || declFile != m.FilePath {
			plan.sites = append(plan.sites, cppRenameSite{file: declFile, line: declLine, reason: "declaration"})
		}
		// A declaration that overrides something whose method is not in the
		// family means the base lives outside the graph (an engine or
		// library class): renaming only the repository side breaks the
		// override.
		declText := lineAt(declFile, declLine)
		if hasIdentifier(declText, "override", "final") && len(eng.FindOverridden(m.ID)) == 0 {
			return nil, fmt.Sprintf("%s is declared override at %s:%d but the method it overrides is not in the graph, so the rename cannot cover the whole override family", m.ID, declFile, declLine)
		}
		// Without a language server the graph has no overrides edges for
		// C++, so a virtual method can look like a family of one. If its
		// class has subclasses, their overrides would be left behind.
		if len(family) == 1 && hasIdentifier(declText, "virtual") {
			if owner, _ := cppOwningClass(eng, m); owner != nil {
				if sub := cppSubclass(eng, owner); sub != nil {
					return nil, fmt.Sprintf("%s is virtual and %s derives from %s, but the graph has no override edges to rename the overrides with it", m.ID, sub.ID, owner.Name)
				}
			}
		}
	}
	return plan, ""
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

// cppOverrideFamily returns node plus every method reachable from it over
// overrides edges in either direction, sorted by ID.
func cppOverrideFamily(eng *query.Engine, node *graph.Node) ([]*graph.Node, string) {
	seen := map[string]*graph.Node{node.ID: node}
	queue := []*graph.Node{node}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		var next []string
		for _, e := range eng.GetOutEdges(cur.ID) {
			if e.Kind == graph.EdgeOverrides {
				next = append(next, e.To)
			}
		}
		for _, e := range eng.GetInEdges(cur.ID) {
			if e.Kind == graph.EdgeOverrides {
				next = append(next, e.From)
			}
		}
		for _, id := range next {
			if _, ok := seen[id]; ok {
				continue
			}
			m := eng.GetSymbol(id)
			if m == nil {
				return nil, fmt.Sprintf("override family member %s of %s is not in the graph", id, node.ID)
			}
			if m.Name != node.Name {
				return nil, fmt.Sprintf("override family member %s is named %q, not %q", m.ID, m.Name, node.Name)
			}
			seen[id] = m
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

// cppMethodDeclaration returns the line that declares m inside its class. A
// method defined inside the class body is its own declaration. An out-of-line
// definition is matched to the single line in the class body that names the
// method and opens a parameter list; none, or more than one (overloads), is a
// refusal, since picking one would be a guess.
func cppMethodDeclaration(eng *query.Engine, m *graph.Node, readLines func(string) []string) (string, int, string) {
	owner, refusal := cppOwningClass(eng, m)
	if refusal != "" {
		return "", 0, refusal
	}
	if owner == nil {
		// Not a class member as far as the graph knows: nothing to declare.
		return m.FilePath, m.StartLine, ""
	}
	if owner.FilePath == m.FilePath && owner.StartLine <= m.StartLine && m.StartLine <= owner.EndLine {
		return m.FilePath, m.StartLine, ""
	}
	found := cppClassBodyDeclarations(readLines(owner.FilePath), owner.StartLine, owner.EndLine, m.Name)
	switch len(found) {
	case 1:
		return owner.FilePath, found[0], ""
	case 0:
		return "", 0, fmt.Sprintf("cannot find the declaration of %s in class %s (%s:%d-%d)", m.ID, owner.Name, owner.FilePath, owner.StartLine, owner.EndLine)
	default:
		return "", 0, fmt.Sprintf("class %s declares %s on %d lines (%s:%v); an overloaded method cannot be renamed one declaration at a time", owner.Name, m.Name, len(found), owner.FilePath, found)
	}
}

// cppOwningClass returns the class node m belongs to, or nil when m names no
// receiver. Out-of-line definitions carry the class name in Meta["receiver"]
// and have no member_of edge when the class lives in another file, so the
// class is found by name in the same repository; a reference edge from m to
// one of several same-named classes breaks the tie.
func cppOwningClass(eng *query.Engine, m *graph.Node) (*graph.Node, string) {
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
		if n.RepoPrefix == m.RepoPrefix && n.Language == m.Language && n.StartLine > 0 {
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

// cppClassBodyDeclarations returns the lines in a class's range where name
// opens a parameter list directly in the class body (brace depth 1), as a
// member declaration does. A call from an inline member body or a namesake in
// a nested class sits deeper, and comments and literals are skipped, so neither
// is taken for an overload.
func cppClassBodyDeclarations(ls []string, start, end int, name string) []int {
	depth := 0
	inComment := false
	var found []int
	for line := start; line <= end && line <= len(ls); line++ {
		text := ls[line-1]
		hit := false
		for i := 0; i < len(text); i++ {
			rest := text[i:]
			switch {
			case inComment:
				if strings.HasPrefix(rest, "*/") {
					inComment = false
					i++
				}
			case strings.HasPrefix(rest, "//"):
				i = len(text)
			case strings.HasPrefix(rest, "/*"):
				inComment = true
				i++
			case text[i] == '"' || text[i] == '\'':
				quote := text[i]
				for i++; i < len(text) && text[i] != quote; i++ {
					if text[i] == '\\' {
						i++
					}
				}
			case text[i] == '{':
				depth++
			case text[i] == '}':
				depth--
			case depth == 1 && !hit && strings.HasPrefix(rest, name) && identifierBoundary(text, i, i+len(name)):
				hit = strings.HasPrefix(strings.TrimLeft(text[i+len(name):], " \t"), "(")
			}
		}
		if hit {
			found = append(found, line)
		}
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
