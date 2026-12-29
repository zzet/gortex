package resolver

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// parentImportMeta names the hierarchy-edge metadata that carries an explicit
// imported module binding (#3402). Checked by key so the same-file preference
// and import-based disambiguation compose without a hard dependency between
// their packages.
const parentImportMeta = "parent_import"

// sameFileParentType picks an unqualified parent declared in the subclass's own
// file. Python, TypeScript and the other languages that use resolveTypeRef
// resolve a bare base name in the enclosing file's scope first, so a same-named
// type in another file cannot be the parent when the file defines that name
// itself. bestTypeCandidate's canonical-definition rank (real, non-test,
// top-level, exported) still applies among same-file definitions, and its
// same-directory tiebreak is superseded by the exact-file match here.
//
// The preference only fires when the edge names nothing that points elsewhere:
// no qualifier before the name, no imported-parent binding, and no namespace /
// FQN narrowing that already selected a different declaration set. A name that
// the same file imports after defining it locally (Python's later binding wins)
// also leaves the choice to the ordinary ranker.
func (r *Resolver) sameFileParentType(e *graph.Edge, name string, candidates []*graph.Node, narrowed bool) *graph.Node {
	if e.Kind != graph.EdgeExtends && e.Kind != graph.EdgeImplements && e.Kind != graph.EdgeComposes {
		return nil
	}
	if narrowed || e.FilePath == "" || strings.ContainsAny(name, ".\\:") {
		return nil
	}
	// C# and PHP already narrow bare parent names using per-file namespace
	// and enclosing-type scopes, which are finer-grained than the file.
	if strings.HasSuffix(e.FilePath, ".cs") {
		return nil
	}
	if _, qualified := e.Meta["base_path"].(string); qualified {
		return nil
	}
	if fqn, _ := e.Meta["target_fqn"].(string); fqn != "" {
		return nil
	}
	if _, imported := e.Meta[parentImportMeta].(string); imported {
		return nil
	}

	var same []*graph.Node
	for _, c := range candidates {
		if c.Kind != graph.KindType && c.Kind != graph.KindInterface {
			continue
		}
		if c.FilePath != e.FilePath || graph.IsStub(c.ID) || nodeIsSyntheticOrExternal(c) {
			continue
		}
		if c.StartLine > 0 && e.Line > 0 && c.StartLine > e.Line {
			continue
		}
		if r.sameFileImportsNameLater(e, name, c.StartLine) {
			continue
		}
		same = append(same, c)
	}
	return bestTypeCandidate(same, r.dirFor(e.FilePath))
}

// sameFileImportsNameLater reports whether the subclass's file binds name in
// an import statement that comes after line (and no later than the parent
// edge itself). In Python, `from app import Base` below `class Base:` rebinds
// the name for a subsequent `class Top(Base)`; the imported definition then
// wins over the local one. Aliased imports are matched by their local alias.
func (r *Resolver) sameFileImportsNameLater(e *graph.Edge, name string, line int) bool {
	for _, imp := range r.graph.GetOutEdges(e.FilePath) {
		if imp == nil || imp.Kind != graph.EdgeImports || imp.FilePath != e.FilePath {
			continue
		}
		if imp.Line <= line || (e.Line > 0 && imp.Line > e.Line) {
			continue
		}
		local := importLocalName(imp)
		if local != "" && local == name {
			return true
		}
	}
	return false
}

// importLocalName extracts the identifier an import edge binds in its file,
// covering the `unresolved::import::mod::Name`, `unresolved::extern::mod.Name::Name`
// and `alias` shapes emitted by the language extractors.
func importLocalName(e *graph.Edge) string {
	if e.Alias != "" {
		return e.Alias
	}
	if alias, ok := e.Meta["import_alias"].(string); ok && alias != "" {
		return alias
	}
	target := e.To
	if i := strings.LastIndex(target, "::"); i >= 0 {
		target = target[i+2:]
	}
	if target == "" || strings.ContainsAny(target, ".\\/:") {
		return ""
	}
	return target
}
