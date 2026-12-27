package languages

import (
	"cmp"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// maxOwnerEvidence bounds what a member records about where its type comes from.
// Each member of a file has a copy, and no real path or list of globs is as long.
const maxOwnerEvidence = 1024

// linkRustOuterOwners leaves the owner of an impl's members open if the file
// does not declare the type. rust_path says where the impl takes the name from,
// so that the resolver can tell the type from others of its name: the path of
// the type, or the globs that can bring it in, separated by commas.
//
// A name that no use declaration of the module can bring in is a type of the
// prelude or a type parameter. No type of another file has a claim on that one.
func linkRustOuterOwners(impls []*sitter.Node, filePath string, src []byte, result *parser.ExtractionResult) {
	declared := make(map[string]struct{}, len(result.Nodes))
	inImpl := make(map[string]bool)
	for _, n := range result.Nodes {
		if n.Meta["rust_in_impl"] == true {
			inImpl[n.ID] = true
		} else {
			declared[n.ID] = struct{}{}
		}
	}
	var outer []*graph.Edge
	for _, e := range result.Edges {
		if e.Kind != graph.EdgeMemberOf || !strings.HasPrefix(e.To, filePath+"::") {
			continue
		}
		if _, ok := declared[e.To]; !ok {
			outer = append(outer, e)
		}
	}
	if len(outer) == 0 {
		return
	}
	// The innermost impl block at each line: the last one that begins there.
	slices.SortStableFunc(impls, func(a, b *sitter.Node) int { return cmp.Compare(a.StartByte(), b.StartByte()) })
	at := make(map[int]*sitter.Node)
	// Several can share a line. There the name tells them apart.
	type start struct {
		line int
		name string
	}
	begins := make(map[start]*sitter.Node, len(impls))
	for _, impl := range impls {
		if written := impl.ChildByFieldName("type"); written != nil {
			begins[start{int(impl.StartPoint().Row) + 1, rustImplReceiverName(written.Content(src))}] = impl
		}
		for line := int(impl.StartPoint().Row) + 1; line <= int(impl.EndPoint().Row)+1; line++ {
			at[line] = impl
		}
	}
	uses := rustUses{src: src, scopes: make(map[uintptr]*rustStdModule)}
	paths := make(map[*sitter.Node]string)
	for _, e := range outer {
		impl := begins[start{e.Line, strings.TrimPrefix(e.To, filePath+"::")}]
		if impl == nil {
			impl = at[e.Line]
		}
		if impl == nil {
			continue
		}
		path, known := paths[impl]
		if !known {
			if path = rustOuterTypePath(impl, src, uses); len(path) > maxOwnerEvidence {
				path = ""
			}
			paths[impl] = path
		}
		if path == "" {
			// The ID can still be the one of an associated type of the name.
			if inImpl[e.To] {
				e.To = graph.UnresolvedMarker + strings.TrimPrefix(e.To, filePath+"::")
			}
			continue
		}
		name := rustLastPathSegment(path)
		if name == "*" {
			name = rustTraitPathBaseName(rustImplReceiverName(impl.ChildByFieldName("type").Content(src)))
		}
		e.To = graph.UnresolvedMarker + name
		if e.Meta == nil {
			e.Meta = make(map[string]any, 1)
		}
		e.Meta["rust_path"] = path
	}
}

func rustOuterTypePath(impl *sitter.Node, src []byte, uses rustUses) string {
	written := impl.ChildByFieldName("type")
	if written == nil {
		return ""
	}
	path, _, _ := strings.Cut(rustImplReceiverName(written.Content(src)), "<")
	path = strings.TrimPrefix(strings.Join(strings.Fields(path), ""), "::")
	if path == "" || strings.ContainsFunc(path, func(r rune) bool { return r != ':' && r != '_' && !isRustIdentRune(r) }) {
		return "" // a tuple, a function, a macro
	}
	if !strings.Contains(path, "::") && slices.ContainsFunc(rustTypeParams(impl, src), func(p map[string]string) bool { return p["name"] == path }) {
		return ""
	}
	visible := uses.visibleFrom(impl)
	seen := make(map[string]bool)
	for len(path) <= maxOwnerEvidence {
		head, tail, qualified := strings.Cut(path, "::")
		// The nearest declaration of the name counts.
		i := slices.IndexFunc(visible, func(m *rustStdModule) bool { _, ok := m.imports[head]; return ok })
		if i < 0 || seen[head] {
			break
		}
		source := visible[i].imports[head]
		if source == "" {
			return "" // two imports have the name
		}
		seen[head] = true
		path = strings.TrimPrefix(strings.Join(strings.Fields(source), ""), "::")
		if qualified {
			path += "::" + tail
		}
	}
	if strings.Contains(path, "::") {
		if rustStandardPath(path) {
			return ""
		}
		return path
	}
	var globs []string
	size := 0
	for _, m := range visible {
		for _, glob := range m.globs {
			glob += "::*"
			if rustStandardPath(glob) || slices.Contains(globs, glob) {
				continue
			}
			if size += len(glob); size > maxOwnerEvidence {
				return ""
			}
			globs = append(globs, glob)
		}
	}
	return strings.Join(globs, ",")
}

// rustUses collects the use declarations of each scope once.
type rustUses struct {
	src    []byte
	scopes map[uintptr]*rustStdModule
}

// visibleFrom returns the scopes around n with use declarations, the nearest
// first, up to its module: a module does not see those of the one around it.
func (u rustUses) visibleFrom(n *sitter.Node) []*rustStdModule {
	var visible []*rustStdModule
	for scope := n.Parent(); scope != nil; scope = scope.Parent() {
		m, known := u.scopes[scope.Id()]
		if !known {
			m = &rustStdModule{src: u.src, imports: make(map[string]string)}
			for item := range scope.NamedChildren() {
				if item.Type() == "use_declaration" {
					m.addUse(item.ChildByFieldName("argument"), "")
				}
			}
			delete(m.imports, "") // stands for the globs
			u.scopes[scope.Id()] = m
		}
		if len(m.imports)+len(m.globs) > 0 {
			visible = append(visible, m)
		}
		if scope.Parent() != nil && scope.Parent().Type() == "mod_item" {
			break
		}
	}
	return visible
}

func rustStandardPath(path string) bool {
	head, _, _ := strings.Cut(strings.TrimPrefix(path, "::"), "::")
	return head == "std" || head == "core" || head == "alloc"
}

func isRustIdentRune(r rune) bool {
	return r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r > 127
}

// stampRustReexports notes on the file node what the file re-exports at its
// root, a path per line. A save that changes only that can then be told from
// the nodes, without reading edges.
func stampRustReexports(file *graph.Node, edges []*graph.Edge) {
	var sources strings.Builder
	for _, e := range edges {
		source, _ := e.Meta["rust_source_use_path"].(string)
		if e.Kind == graph.EdgeImports && e.Meta["reexport"] == true && e.Meta["rust_use_non_root"] != true && source != "" {
			sources.WriteString(strings.Join(strings.Fields(source), " ") + "\n")
		}
	}
	if sources.Len() == 0 {
		return
	}
	if file.Meta == nil {
		file.Meta = make(map[string]any, 1)
	}
	file.Meta["rust_reexports"] = sources.String()
}
