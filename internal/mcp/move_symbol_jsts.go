package mcp

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/astquery"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// move_symbol for TypeScript and JavaScript ES modules.
//
// The move works on byte ranges from the tree-sitter grammars the indexer
// already uses. The declaration is cut out of the source file as written and
// appended to the target, and import and export statements are edited in
// place, so code outside the edited specifiers keeps its comments and
// formatting. Forms this version cannot rewrite safely (default exports,
// CommonJS, namespace imports that use the name, `export *`, imports through
// a path alias or a package name) are refused before any file is written.

// isJSTSModulePath reports whether p is a TypeScript or JavaScript file that
// move_symbol treats as an ES module. Declaration files and the CommonJS
// extensions are left out.
func isJSTSModulePath(p string) bool {
	lower := strings.ToLower(p)
	if strings.HasSuffix(lower, ".d.ts") || strings.HasSuffix(lower, ".d.mts") || strings.HasSuffix(lower, ".d.cts") {
		return false
	}
	switch filepath.Ext(lower) {
	case ".ts", ".tsx", ".mts", ".js", ".jsx", ".mjs":
		return true
	}
	return false
}

// isJSTSSourcePath reports whether p is any TypeScript or JavaScript source,
// CommonJS included. Such files are scanned for imports of the moved name.
func isJSTSSourcePath(p string) bool {
	if isJSTSModulePath(p) {
		return true
	}
	switch strings.ToLower(filepath.Ext(p)) {
	case ".cts", ".cjs":
		return true
	}
	return false
}

func isTypeScriptPath(p string) bool {
	switch strings.ToLower(filepath.Ext(p)) {
	case ".ts", ".tsx", ".mts", ".cts":
		return true
	}
	return false
}

// jstsSpec is one name in a named import or export clause.
type jstsSpec struct {
	name, alias string
	start, end  int
}

func (s jstsSpec) local() string {
	if s.alias != "" {
		return s.alias
	}
	return s.name
}

// jstsRef is an import statement, or an export statement with a source.
type jstsRef struct {
	start, end         int
	isExport           bool
	star               bool // export * from, export * as ns from
	requireForm        bool // import x = require('...')
	typeOnly           bool // import type / export type
	spec               string
	specStart, specEnd int // the string literal, quotes included
	defaultLocal       string
	defaultEnd         int
	nsLocal            string
	named              []jstsSpec
	hasClause          bool
	clauseStart        int
	clauseEnd          int
}

func (r *jstsRef) bindings() int {
	n := len(r.named)
	if r.defaultLocal != "" {
		n++
	}
	if r.nsLocal != "" {
		n++
	}
	return n
}

// jstsDecl is a top-level declaration.
type jstsDecl struct {
	name      string
	exported  bool
	isDefault bool
	single    bool // the statement declares only this name
	typeOnly  bool // interface or type alias
	hoisted   bool // function declaration, usable before its statement
	count     int  // statements that declare the name (overloads, merging)
	start     int  // first leading comment line, or the statement's line
	end       int  // end of the statement, or of a comment on the same line
	lineStart bool // the statement starts its own line
}

// jstsModule is what move_symbol needs to know about one file.
type jstsModule struct {
	abs           string
	src           []byte
	hasError      bool
	refs          []jstsRef
	decls         map[string]*jstsDecl
	localExports  map[string]bool // export { a } without a source, export default a
	defaultName   string          // name of the default export, if it has one
	exportAssign  bool            // export = x
	dynamic       []string        // specifiers passed to import() and require()
	directives    []string        // leading 'use ...' directives
	directiveEnd  int
	idents        map[string]int // identifier uses outside import and re-export statements
	valueIdents   map[string]int // the subset of idents in value positions
	qualified     map[string]bool
	focusIdents   map[string]bool // identifiers inside the focus declaration
	focusHasJSX   bool
	semicolons    bool
	quote         byte
	lastImportEnd int // end of the last import statement, -1 when none
	// Top-level statements, other than imports and re-exports, that run
	// code when the module loads.
	effects []jstsEffect
}

// jstsEffect is a top-level statement that runs code when its module loads.
type jstsEffect struct {
	start, line int
}

// effectOutside returns the line of the first statement outside
// [start, end) that runs code at load time, or 0.
func (m *jstsModule) effectOutside(start, end int) int {
	for _, e := range m.effects {
		if e.start < start || e.start >= end {
			return e.line
		}
	}
	return 0
}

// effectWithin returns the line of the first statement inside [start, end)
// that runs code at load time, or 0.
func (m *jstsModule) effectWithin(start, end int) int {
	for _, e := range m.effects {
		if e.start >= start && e.start < end {
			return e.line
		}
	}
	return 0
}

var jstsDeclTypes = map[string]bool{
	"function_declaration":           true,
	"generator_function_declaration": true,
	"function_signature":             true,
	"class_declaration":              true,
	"abstract_class_declaration":     true,
	"interface_declaration":          true,
	"type_alias_declaration":         true,
	"enum_declaration":               true,
	"lexical_declaration":            true,
	"variable_declaration":           true,
	"internal_module":                true,
	"module":                         true,
}

func jstsText(src []byte, n *sitter.Node) string {
	return string(src[n.StartByte():n.EndByte()])
}

func jstsWalk(n *sitter.Node, visit func(*sitter.Node) bool) {
	if n == nil || !visit(n) {
		return
	}
	for i := 0; i < int(n.NamedChildCount()); i++ {
		jstsWalk(n.NamedChild(i), visit)
	}
}

func jstsHasChild(n *sitter.Node, typ string) bool {
	for i := 0; i < int(n.ChildCount()); i++ {
		if c := n.Child(i); c != nil && c.Type() == typ {
			return true
		}
	}
	return false
}

// jstsInertStatement reports whether a top-level statement only declares
// things, so that evaluating it runs no code. Anything it cannot show to be
// inert counts as running code.
func jstsInertStatement(src []byte, n *sitter.Node) bool {
	switch n.Type() {
	case "comment", "empty_statement", "function_declaration", "generator_function_declaration",
		"function_signature", "interface_declaration", "type_alias_declaration", "ambient_declaration":
		return true
	case "export_statement":
		if n.ChildByFieldName("decorator") != nil || jstsHasChild(n, "decorator") {
			return false
		}
		if d := n.ChildByFieldName("declaration"); d != nil {
			return jstsInertStatement(src, d)
		}
		if v := n.ChildByFieldName("value"); v != nil {
			return jstsPure(v)
		}
		for i := 0; i < int(n.NamedChildCount()); i++ {
			if c := n.NamedChild(i); c.Type() != "export_clause" && c.Type() != "comment" {
				return false
			}
		}
		return true
	case "class_declaration", "abstract_class_declaration":
		return jstsInertClass(n)
	case "enum_declaration":
		body := n.ChildByFieldName("body")
		if body == nil {
			return true
		}
		for i := 0; i < int(body.NamedChildCount()); i++ {
			if c := body.NamedChild(i); c.Type() == "enum_assignment" {
				if v := c.ChildByFieldName("value"); v != nil && !jstsPure(v) {
					return false
				}
			}
		}
		return true
	case "lexical_declaration", "variable_declaration":
		for i := 0; i < int(n.NamedChildCount()); i++ {
			c := n.NamedChild(i)
			if c.Type() != "variable_declarator" {
				continue
			}
			if v := c.ChildByFieldName("value"); v != nil && !jstsPure(v) {
				return false
			}
		}
		return true
	case "expression_statement":
		return n.NamedChildCount() == 1 && n.NamedChild(0).Type() == "string"
	}
	return false
}

// jstsPure reports whether evaluating an expression runs no code: literals,
// names, functions, and literals built only from those.
func jstsPure(n *sitter.Node) bool {
	switch n.Type() {
	case "number", "string", "true", "false", "null", "undefined", "regex", "identifier",
		"arrow_function", "function_expression", "function", "generator_function", "comment":
		return true
	case "template_string":
		for i := 0; i < int(n.NamedChildCount()); i++ {
			if n.NamedChild(i).Type() == "template_substitution" {
				return false
			}
		}
		return true
	case "class":
		return jstsInertClass(n)
	case "parenthesized_expression", "as_expression", "satisfies_expression", "non_null_expression", "type_assertion":
		return n.NamedChildCount() > 0 && jstsPure(n.NamedChild(0))
	case "unary_expression":
		if op := n.ChildByFieldName("operator"); op != nil && op.Type() == "delete" {
			return false
		}
		arg := n.ChildByFieldName("argument")
		return arg != nil && jstsPure(arg)
	case "array":
		for i := 0; i < int(n.NamedChildCount()); i++ {
			if !jstsPure(n.NamedChild(i)) {
				return false
			}
		}
		return true
	case "object":
		for i := 0; i < int(n.NamedChildCount()); i++ {
			c := n.NamedChild(i)
			switch c.Type() {
			case "shorthand_property_identifier", "method_definition", "comment":
			case "pair":
				k, v := c.ChildByFieldName("key"), c.ChildByFieldName("value")
				if k == nil || k.Type() == "computed_property_name" || v == nil || !jstsPure(v) {
					return false
				}
			default:
				return false
			}
		}
		return true
	}
	return false
}

// jstsInertClass reports whether defining a class runs no code: no
// decorators, no static blocks or static field initializers that run code,
// and a plain name in its extends clause.
func jstsInertClass(n *sitter.Node) bool {
	for i := 0; i < int(n.NamedChildCount()); i++ {
		c := n.NamedChild(i)
		switch c.Type() {
		case "decorator":
			return false
		case "class_heritage":
			ok := true
			jstsWalk(c, func(h *sitter.Node) bool {
				if h.Type() == "extends_clause" {
					if v := h.ChildByFieldName("value"); v != nil && v.Type() != "identifier" {
						ok = false
					}
					return false
				}
				return true
			})
			if !ok {
				return false
			}
		case "class_body":
			for j := 0; j < int(c.NamedChildCount()); j++ {
				mem := c.NamedChild(j)
				switch mem.Type() {
				case "class_static_block", "static_block", "decorator":
					return false
				case "public_field_definition", "field_definition":
					if jstsHasChild(mem, "decorator") {
						return false
					}
					if jstsHasChild(mem, "static") {
						if v := mem.ChildByFieldName("value"); v != nil && !jstsPure(v) {
							return false
						}
					}
				}
			}
		}
	}
	return true
}

func jstsUnquote(lit string) (string, byte) {
	if len(lit) >= 2 && (lit[0] == '\'' || lit[0] == '"' || lit[0] == '`') && lit[len(lit)-1] == lit[0] {
		return lit[1 : len(lit)-1], lit[0]
	}
	return lit, '\''
}

func lineStartOf(src []byte, off int) int {
	for off > 0 && src[off-1] != '\n' {
		off--
	}
	return off
}

func onlySpaceBetween(src []byte, from, to int) bool {
	for _, c := range src[from:to] {
		if c != ' ' && c != '\t' && c != '\r' {
			return false
		}
	}
	return true
}

func newlinesBetween(src []byte, from, to int) int {
	return bytes.Count(src[from:to], []byte("\n"))
}

// parseJSTSModule parses src and collects its imports, exports and top-level
// declarations. focus names the declaration whose identifiers are collected.
func parseJSTSModule(ack *editAcknowledgement, abs string, src []byte, focus string) (*jstsModule, error) {
	lang := parseGateLanguage(abs)
	sl := astquery.DefaultLanguageResolver(lang)
	if sl == nil {
		return nil, fmt.Errorf("no grammar for %s", abs)
	}
	lap := beginEditAcknowledgementLap(ack, editAckParseGate)
	tree, err := parser.ParseFile(src, sl)
	lap.finish()
	if err != nil {
		return nil, fmt.Errorf("could not parse %s: %w", abs, err)
	}
	if tree == nil {
		return nil, fmt.Errorf("could not parse %s", abs)
	}
	pt := parser.NewParseTree(tree, src, lang)
	defer pt.Release()
	root := tree.RootNode()

	m := &jstsModule{
		abs:           abs,
		src:           src,
		hasError:      root.HasError(),
		decls:         map[string]*jstsDecl{},
		localExports:  map[string]bool{},
		idents:        map[string]int{},
		valueIdents:   map[string]int{},
		qualified:     map[string]bool{},
		focusIdents:   map[string]bool{},
		quote:         '\'',
		semicolons:    true,
		lastImportEnd: -1,
	}
	styled := false
	inPrologue := true
	count := int(root.NamedChildCount())
	for i := 0; i < count; i++ {
		n := root.NamedChild(i)
		if n == nil {
			continue
		}
		typ := n.Type()
		if typ == "comment" || typ == "hash_bang_line" {
			continue
		}
		if inPrologue && typ == "expression_statement" && n.NamedChildCount() == 1 && n.NamedChild(0).Type() == "string" {
			d, _ := jstsUnquote(jstsText(src, n.NamedChild(0)))
			m.directives = append(m.directives, d)
			m.directiveEnd = int(n.EndByte())
			continue
		}
		inPrologue = false
		if typ != "import_statement" && (typ != "export_statement" || n.ChildByFieldName("source") == nil) && !jstsInertStatement(src, n) {
			m.effects = append(m.effects, jstsEffect{start: int(n.StartByte()), line: bytes.Count(src[:n.StartByte()], []byte("\n")) + 1})
		}

		switch typ {
		case "import_statement":
			r := m.parseRef(n, false)
			m.refs = append(m.refs, r)
			m.lastImportEnd = r.end
			if !styled {
				styled = true
				m.semicolons = jstsHasChild(n, ";")
				_, m.quote = jstsUnquote(string(src[r.specStart:r.specEnd]))
			}
			continue
		case "export_statement":
			if n.ChildByFieldName("source") != nil {
				m.refs = append(m.refs, m.parseRef(n, true))
				continue
			}
			m.collectIdents(n)
			if jstsHasChild(n, "default") {
				if d := n.ChildByFieldName("declaration"); d != nil {
					if name := d.ChildByFieldName("name"); name != nil {
						m.defaultName = jstsText(src, name)
					}
				} else if v := n.ChildByFieldName("value"); v != nil && v.Type() == "identifier" {
					m.defaultName = jstsText(src, v)
					m.localExports[m.defaultName] = true
				}
				continue
			}
			if jstsHasChild(n, "=") {
				m.exportAssign = true
				continue
			}
			if d := n.ChildByFieldName("declaration"); d != nil {
				m.addDecl(i, root, n, d, true, focus)
				continue
			}
			for j := 0; j < int(n.NamedChildCount()); j++ {
				c := n.NamedChild(j)
				if c.Type() != "export_clause" {
					continue
				}
				for k := 0; k < int(c.NamedChildCount()); k++ {
					if sp := c.NamedChild(k); sp.Type() == "export_specifier" {
						if name := sp.ChildByFieldName("name"); name != nil {
							m.localExports[jstsText(src, name)] = true
						}
					}
				}
			}
			continue
		case "ambient_declaration":
			m.collectIdents(n)
			for j := 0; j < int(n.NamedChildCount()); j++ {
				if d := n.NamedChild(j); jstsDeclTypes[d.Type()] {
					m.addDecl(i, root, n, d, false, focus)
				}
			}
			continue
		}
		m.collectIdents(n)
		if jstsDeclTypes[typ] {
			m.addDecl(i, root, n, n, false, focus)
		}
	}
	return m, nil
}

// parseRef reads an import statement or an export statement with a source.
func (m *jstsModule) parseRef(n *sitter.Node, isExport bool) jstsRef {
	src := m.src
	r := jstsRef{start: int(n.StartByte()), end: int(n.EndByte()), isExport: isExport}
	r.typeOnly = jstsHasChild(n, "type")
	str := n.ChildByFieldName("source")
	for j := 0; j < int(n.NamedChildCount()); j++ {
		c := n.NamedChild(j)
		switch c.Type() {
		case "import_require_clause":
			r.requireForm = true
			str = c.ChildByFieldName("source")
		case "import_clause":
			for k := 0; k < int(c.NamedChildCount()); k++ {
				cc := c.NamedChild(k)
				switch cc.Type() {
				case "identifier":
					r.defaultLocal = jstsText(src, cc)
					r.defaultEnd = int(cc.EndByte())
				case "namespace_import":
					if cc.NamedChildCount() > 0 {
						r.nsLocal = jstsText(src, cc.NamedChild(0))
					}
				case "named_imports":
					r.hasClause = true
					r.clauseStart, r.clauseEnd = int(cc.StartByte()), int(cc.EndByte())
					r.named = m.specs(cc, "import_specifier")
				}
			}
		case "export_clause":
			r.hasClause = true
			r.clauseStart, r.clauseEnd = int(c.StartByte()), int(c.EndByte())
			r.named = m.specs(c, "export_specifier")
		case "namespace_export":
			r.star = true
		}
	}
	if isExport && !r.hasClause {
		r.star = true
	}
	if str != nil {
		r.specStart, r.specEnd = int(str.StartByte()), int(str.EndByte())
		r.spec, _ = jstsUnquote(jstsText(src, str))
	}
	return r
}

func (m *jstsModule) specs(clause *sitter.Node, typ string) []jstsSpec {
	var out []jstsSpec
	for k := 0; k < int(clause.NamedChildCount()); k++ {
		sp := clause.NamedChild(k)
		if sp.Type() != typ {
			continue
		}
		s := jstsSpec{start: int(sp.StartByte()), end: int(sp.EndByte())}
		if name := sp.ChildByFieldName("name"); name != nil {
			s.name = jstsText(m.src, name)
		}
		if alias := sp.ChildByFieldName("alias"); alias != nil {
			s.alias = jstsText(m.src, alias)
		}
		out = append(out, s)
	}
	return out
}

// collectIdents counts identifier uses, qualified names (ns.Name) and
// dynamic imports in a statement that is not an import.
func (m *jstsModule) collectIdents(n *sitter.Node) {
	src := m.src
	jstsWalk(n, func(c *sitter.Node) bool {
		switch c.Type() {
		case "identifier", "shorthand_property_identifier":
			m.idents[jstsText(src, c)]++
			m.valueIdents[jstsText(src, c)]++
		case "type_identifier":
			m.idents[jstsText(src, c)]++
		case "member_expression":
			obj, prop := c.ChildByFieldName("object"), c.ChildByFieldName("property")
			if obj != nil && prop != nil && obj.Type() == "identifier" {
				m.qualified[jstsText(src, obj)+"."+jstsText(src, prop)] = true
			}
		case "nested_type_identifier":
			mod, name := c.ChildByFieldName("module"), c.ChildByFieldName("name")
			if mod != nil && name != nil {
				m.qualified[jstsText(src, mod)+"."+jstsText(src, name)] = true
			}
		case "call_expression":
			fn, args := c.ChildByFieldName("function"), c.ChildByFieldName("arguments")
			if fn != nil && args != nil && args.NamedChildCount() > 0 && args.NamedChild(0).Type() == "string" &&
				(fn.Type() == "import" || (fn.Type() == "identifier" && jstsText(src, fn) == "require")) {
				spec, _ := jstsUnquote(jstsText(src, args.NamedChild(0)))
				m.dynamic = append(m.dynamic, spec)
			}
		}
		return true
	})
}

// addDecl records the names a top-level statement declares. stmt is the
// statement (with its export keyword and decorators), decl the declaration
// inside it.
func (m *jstsModule) addDecl(i int, root, stmt, decl *sitter.Node, exported bool, focus string) {
	src := m.src
	var names []string
	single := true
	switch decl.Type() {
	case "lexical_declaration", "variable_declaration":
		declarators := 0
		for j := 0; j < int(decl.NamedChildCount()); j++ {
			vd := decl.NamedChild(j)
			if vd.Type() != "variable_declarator" {
				continue
			}
			declarators++
			name := vd.ChildByFieldName("name")
			if name == nil {
				continue
			}
			if name.Type() == "identifier" {
				names = append(names, jstsText(src, name))
				continue
			}
			single = false
			jstsWalk(name, func(c *sitter.Node) bool {
				switch c.Type() {
				case "identifier", "shorthand_property_identifier_pattern":
					names = append(names, jstsText(src, c))
				}
				return true
			})
		}
		if declarators != 1 {
			single = false
		}
	default:
		if name := decl.ChildByFieldName("name"); name != nil {
			names = append(names, jstsText(src, name))
		}
	}
	if len(names) == 0 {
		return
	}

	start, end := int(stmt.StartByte()), int(stmt.EndByte())
	lineStart := onlySpaceBetween(src, lineStartOf(src, start), start)
	// Leading comments that sit directly above the statement belong to it.
	first := start
	for j := i - 1; j >= 0; j-- {
		c := root.NamedChild(j)
		if c == nil || c.Type() != "comment" {
			break
		}
		cs, ce := int(c.StartByte()), int(c.EndByte())
		if newlinesBetween(src, ce, first) > 1 || !onlySpaceBetween(src, lineStartOf(src, cs), cs) {
			break
		}
		first = cs
	}
	// A comment on the statement's last line belongs to it too.
	if next := root.NamedChild(i + 1); next != nil && next.Type() == "comment" {
		if newlinesBetween(src, end, int(next.StartByte())) == 0 {
			end = int(next.EndByte())
		}
	}
	for _, name := range names {
		d := m.decls[name]
		if d == nil {
			d = &jstsDecl{name: name}
			m.decls[name] = d
		}
		d.count++
		d.exported = d.exported || exported
		d.single = single && len(names) == 1
		d.typeOnly = decl.Type() == "interface_declaration" || decl.Type() == "type_alias_declaration"
		d.hoisted = decl.Type() == "function_declaration" || decl.Type() == "generator_function_declaration"
		d.start = lineStartOf(src, first)
		d.end = end
		d.lineStart = lineStart
	}
	if focus != "" && slices.Contains(names, focus) {
		jstsWalk(decl, func(c *sitter.Node) bool {
			switch c.Type() {
			case "identifier", "type_identifier", "shorthand_property_identifier":
				m.focusIdents[jstsText(src, c)] = true
			case "nested_type_identifier":
				if mod := c.ChildByFieldName("module"); mod != nil {
					m.focusIdents[jstsText(src, mod)] = true
				}
			case "jsx_element", "jsx_self_closing_element", "jsx_fragment":
				m.focusHasJSX = true
			}
			return true
		})
		// Decorators of an exported class are children of the export statement.
		for j := 0; j < int(stmt.NamedChildCount()); j++ {
			if c := stmt.NamedChild(j); c.Type() == "decorator" {
				jstsWalk(c, func(cc *sitter.Node) bool {
					if cc.Type() == "identifier" {
						m.focusIdents[jstsText(src, cc)] = true
					}
					return true
				})
			}
		}
	}
}

// binding returns the import that binds local in m, if any.
func (m *jstsModule) binding(local string) (*jstsRef, int, string) {
	for ri := range m.refs {
		r := &m.refs[ri]
		if r.isExport {
			continue
		}
		if r.defaultLocal == local {
			return r, -1, "default"
		}
		if r.nsLocal == local {
			return r, -1, "*"
		}
		for k, sp := range r.named {
			if sp.local() == local {
				return r, k, sp.name
			}
		}
	}
	return nil, -1, ""
}

// insertPoint is where new import statements go: after the last import, else
// after the directive prologue, else at the top.
func (m *jstsModule) insertPoint() (int, bool) {
	at := m.lastImportEnd
	if at < 0 {
		at = m.directiveEnd
	}
	if at <= 0 {
		return 0, false
	}
	for at < len(m.src) && m.src[at] != '\n' {
		at++
	}
	if at < len(m.src) {
		return at + 1, true
	}
	return at, true
}

func (m *jstsModule) importLine(isExport, typeOnly bool, clause, spec string) string {
	var b strings.Builder
	if isExport {
		b.WriteString("export ")
	} else {
		b.WriteString("import ")
	}
	if typeOnly {
		b.WriteString("type ")
	}
	b.WriteString(clause)
	b.WriteString(" from ")
	b.WriteByte(m.quote)
	b.WriteString(spec)
	b.WriteByte(m.quote)
	if m.semicolons {
		b.WriteByte(';')
	}
	return b.String()
}

// jstsEdit replaces src[start:end] with text.
type jstsEdit struct {
	start, end int
	text       string
}

func applyJSTSEdits(src []byte, edits []jstsEdit) ([]byte, error) {
	sort.SliceStable(edits, func(i, j int) bool { return edits[i].start < edits[j].start })
	var b bytes.Buffer
	pos := 0
	for _, e := range edits {
		if e.start < pos || e.end < e.start || e.end > len(src) {
			return nil, fmt.Errorf("internal error: overlapping edits")
		}
		b.Write(src[pos:e.start])
		b.WriteString(e.text)
		pos = e.end
	}
	b.Write(src[pos:])
	return b.Bytes(), nil
}

// removeStatement takes out a statement, with its line when nothing else is
// on it.
func removeStatement(src []byte, start, end int) jstsEdit {
	ls := lineStartOf(src, start)
	le := end
	for le < len(src) && (src[le] == ' ' || src[le] == '\t' || src[le] == '\r') {
		le++
	}
	if onlySpaceBetween(src, ls, start) && (le == len(src) || src[le] == '\n') {
		if le < len(src) {
			le++
		}
		return jstsEdit{start: ls, end: le}
	}
	return jstsEdit{start: start, end: end}
}

// removeSpecs takes the named specifiers in drop out of r. When nothing else
// stays bound the whole statement goes. A default or namespace binding is
// only removed with its statement.
func removeSpecs(src []byte, r *jstsRef, drop map[int]bool, dropOthers bool) []jstsEdit {
	if len(drop) == 0 {
		return nil
	}
	others := r.bindings() - len(r.named)
	if len(drop) == len(r.named) && (others == 0 || dropOthers) {
		return []jstsEdit{removeStatement(src, r.start, r.end)}
	}
	if len(drop) == len(r.named) {
		// import D, { a } from '...' keeps D.
		return []jstsEdit{{start: r.defaultEnd, end: r.clauseEnd}}
	}
	var edits []jstsEdit
	for i := 0; i < len(r.named); {
		if !drop[i] {
			i++
			continue
		}
		j := i
		for j+1 < len(r.named) && drop[j+1] {
			j++
		}
		if i > 0 {
			edits = append(edits, jstsEdit{start: r.named[i-1].end, end: r.named[j].end})
		} else {
			edits = append(edits, jstsEdit{start: r.named[i].start, end: r.named[j+1].start})
		}
		i = j + 1
	}
	return edits
}

// addSpec adds one specifier to r's clause.
func addSpec(src []byte, r *jstsRef, text string) jstsEdit {
	if len(r.named) > 0 {
		return jstsEdit{start: r.named[len(r.named)-1].end, end: r.named[len(r.named)-1].end, text: ", " + text}
	}
	if r.hasClause {
		return jstsEdit{start: r.clauseStart + 1, end: r.clauseEnd - 1, text: " " + text + " "}
	}
	return jstsEdit{start: r.defaultEnd, end: r.defaultEnd, text: ", { " + text + " }"}
}

func sameJSTSPath(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func isRelativeSpec(spec string) bool {
	return spec == "." || spec == ".." || strings.HasPrefix(spec, "./") || strings.HasPrefix(spec, "../")
}

var jstsRuntimeToSource = map[string][]string{
	".js":  {".ts", ".tsx"},
	".jsx": {".tsx"},
	".mjs": {".mts"},
	".cjs": {".cts"},
}

// resolveJSTSSpec returns the file a relative specifier in fromAbs points to,
// or "" when it is not relative or names no file.
func resolveJSTSSpec(fromAbs, spec string) string {
	for _, c := range jstsSpecCandidates(fromAbs, spec) {
		if fi, err := os.Stat(c); err == nil && !fi.IsDir() {
			return filepath.Clean(c)
		}
	}
	return ""
}

// specNamesFile reports whether a relative specifier in fromAbs would
// resolve to abs, whether or not abs exists yet.
func specNamesFile(fromAbs, spec, abs string) bool {
	for _, c := range jstsSpecCandidates(fromAbs, spec) {
		if sameJSTSPath(c, abs) {
			return true
		}
	}
	return false
}

// jstsSpecCandidates lists the files a relative specifier in fromAbs may
// name, in the order resolution tries them, or nothing for a package.
func jstsSpecCandidates(fromAbs, spec string) []string {
	if !isRelativeSpec(spec) {
		return nil
	}
	base := filepath.Join(filepath.Dir(fromAbs), filepath.FromSlash(spec))
	var cands []string
	mapped := jstsRuntimeToSource[strings.ToLower(filepath.Ext(base))]
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	if isTypeScriptPath(fromAbs) {
		for _, e := range mapped {
			cands = append(cands, stem+e)
		}
		cands = append(cands, base)
	} else {
		cands = append(cands, base)
		for _, e := range mapped {
			cands = append(cands, stem+e)
		}
	}
	for _, e := range jsBarrelExts {
		cands = append(cands, base+e)
	}
	for _, e := range jsBarrelExts {
		cands = append(cands, filepath.Join(base, "index"+e))
	}
	return cands
}

func jstsRuntimeExt(ext string) string {
	switch strings.ToLower(ext) {
	case ".ts", ".tsx":
		return ".js"
	case ".mts":
		return ".mjs"
	case ".cts":
		return ".cjs"
	}
	return ext
}

func knownJSTSExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs":
		return true
	}
	return false
}

// specFor builds the specifier that points from fromAbs to toAbs, written in
// the same style as oldSpec (which pointed to oldResolved): without an
// extension, with the file's own extension, or with the runtime one.
func specFor(fromAbs, toAbs, oldSpec, oldResolved string) string {
	rel, err := filepath.Rel(filepath.Dir(fromAbs), toAbs)
	if err != nil {
		rel = toAbs
	}
	rel = filepath.ToSlash(rel)
	if !strings.HasPrefix(rel, "../") {
		rel = "./" + rel
	}
	toExt := filepath.Ext(toAbs)
	noExt := strings.TrimSuffix(rel, toExt)
	oldExt := path.Ext(oldSpec)
	switch {
	case oldExt == "" || !knownJSTSExt(oldExt):
		return noExt
	case strings.EqualFold(oldExt, filepath.Ext(oldResolved)):
		return rel
	default:
		return noExt + jstsRuntimeExt(toExt)
	}
}

// rebaseSpec rewrites a relative specifier written in fromDir so it points to
// the same place from toDir. Other specifiers are returned unchanged.
func rebaseSpec(fromDir, toDir, spec string) string {
	if !isRelativeSpec(spec) || fromDir == toDir {
		return spec
	}
	abs := filepath.Join(fromDir, filepath.FromSlash(spec))
	rel, err := filepath.Rel(toDir, abs)
	if err != nil {
		return spec
	}
	rel = filepath.ToSlash(rel)
	if rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return rel
	}
	return "./" + rel
}

// styleSpec returns a specifier of m and the file it resolves to, so a new
// import in m can be written in the same style. ("", "") means no extension.
func (m *jstsModule) styleSpec() (string, string) {
	for _, r := range m.refs {
		if res := resolveJSTSSpec(m.abs, r.spec); res != "" {
			return r.spec, res
		}
	}
	return "", ""
}

// spliceOutRange removes src[start:end] with its line break. One blank line
// next to it goes too, the one after it when there is one, so the code around
// keeps a single blank line between declarations.
func spliceOutRange(src []byte, start, end int) []byte {
	end = skipLineBreak(src, end)
	if next := skipLineBreak(src, end); next > end && onlySpaceBetween(src, end, next) {
		end = next
	} else if start > 1 && src[start-1] == '\n' && (src[start-2] == '\n' || (src[start-2] == '\r' && start > 2 && src[start-3] == '\n')) {
		start = lineStartOf(src, start-1)
	}
	out := make([]byte, 0, len(src)-(end-start))
	out = append(out, src[:start]...)
	return append(out, src[end:]...)
}

// tidyBlankLines removes the blank lines that removed import statements
// leave behind: a leading blank line, and a second blank line in a row. A file
// that already had either is left as it is, so blank lines inside string
// literals never change.
func tidyBlankLines(before, after []byte) []byte {
	after = bytes.ReplaceAll(after, []byte("\r\n"), []byte("\n"))
	if len(before) > 0 && before[0] != '\n' && before[0] != '\r' {
		after = bytes.TrimLeft(after, "\n")
	}
	if !bytes.Contains(bytes.ReplaceAll(before, []byte("\r\n"), []byte("\n")), []byte("\n\n\n")) {
		for bytes.Contains(after, []byte("\n\n\n")) {
			after = bytes.ReplaceAll(after, []byte("\n\n\n"), []byte("\n\n"))
		}
	}
	if bytes.Contains(before, []byte("\r\n")) {
		after = bytes.ReplaceAll(after, []byte("\n"), []byte("\r\n"))
	}
	return after
}

// targetLoadEffect says what loading the target runs beyond what loading the
// source already runs, or "" when it runs nothing more: its top-level
// statements only declare things, and its imports load only the source or
// modules that the source loads too.
func targetLoadEffect(tgt, src *jstsModule, srcAbs, tgtAbs string) string {
	if line := tgt.effectOutside(0, 0); line != 0 {
		return fmt.Sprintf("runs code when it loads (line %d)", line)
	}
	sourceLoads := func(spec, res string) bool {
		for _, r := range src.refs {
			if r.typeOnly {
				continue
			}
			sres := resolveJSTSSpec(srcAbs, r.spec)
			if res != "" && sres != "" && sameJSTSPath(res, sres) {
				return true
			}
			if res == "" && sres == "" && !isRelativeSpec(spec) && r.spec == spec {
				return true
			}
		}
		return false
	}
	for _, r := range tgt.refs {
		if r.typeOnly {
			continue
		}
		res := resolveJSTSSpec(tgtAbs, r.spec)
		if res != "" && sameJSTSPath(res, srcAbs) {
			continue
		}
		if !sourceLoads(r.spec, res) {
			return fmt.Sprintf("loads %q, which %s does not load", r.spec, filepath.Base(srcAbs))
		}
	}
	return ""
}

// loadsAtRuntime reports whether import statement r loads its module
// whatever the compiler settings: a bare import, any import in JavaScript,
// or a TypeScript import with a binding m uses as a value. TypeScript drops
// other imports unless settings such as verbatimModuleSyntax keep them.
func (m *jstsModule) loadsAtRuntime(r *jstsRef) bool {
	if r.typeOnly {
		return false
	}
	if r.bindings() == 0 || !isTypeScriptPath(m.abs) {
		return true
	}
	for _, local := range []string{r.defaultLocal, r.nsLocal} {
		if local != "" && m.valueIdents[local] > 0 {
			return true
		}
	}
	for _, sp := range r.named {
		if m.valueIdents[sp.local()] > 0 {
			return true
		}
	}
	return false
}

// jstsLoadOrder lists the modules m loads at runtime, each once, in the
// order of their first load. With elide, a TypeScript import whose bindings
// are used only as types does not count, as the compiler drops it by
// default; without, it counts, as under verbatimModuleSyntax.
// planned names the move's target, which may not exist yet: a specifier
// that would resolve to it counts as it.
func jstsLoadOrder(m *jstsModule, elide bool, planned string) []string {
	var order []string
	seen := map[string]bool{}
	for ri := range m.refs {
		r := &m.refs[ri]
		if r.typeOnly || r.requireForm {
			continue
		}
		if elide && !r.isExport && !m.loadsAtRuntime(r) {
			continue
		}
		key := jstsModuleKey(m.abs, r.spec)
		if strings.HasPrefix(key, "pkg:") && planned != "" && specNamesFile(m.abs, r.spec, planned) {
			key = jstsFileKey(planned)
		}
		if !seen[key] {
			seen[key] = true
			order = append(order, key)
		}
	}
	return order
}

// loadOrderChange compares the modules a file loads before and after a
// move, under both readings of TypeScript import elision. The order of the
// modules it loaded before must stay the same. The target may be loaded
// for the first time only after the source, unless free says loading it
// runs nothing and loads nothing. It returns a description of the first
// difference, or "".
func loadOrderChange(before, after *jstsModule, srcAbs, tgtAbs string, free bool) string {
	srcKey, tgtKey := jstsFileKey(srcAbs), jstsFileKey(tgtAbs)
	for _, elide := range []bool{false, true} {
		old, cur := jstsLoadOrder(before, elide, tgtAbs), jstsLoadOrder(after, elide, tgtAbs)
		oldHas := slices.Contains(old, tgtKey)
		kept := cur
		if !oldHas {
			kept = slices.DeleteFunc(slices.Clone(cur), func(k string) bool { return k == tgtKey })
			if ti := slices.Index(cur, tgtKey); ti >= 0 && !free {
				si := slices.Index(cur, srcKey)
				if si < 0 || si > ti {
					return "it would load the target before the source"
				}
			}
		}
		if !slices.Equal(old, kept) {
			return fmt.Sprintf("its modules would load in a different order (%s, then %s)", describeLoadOrder(old), describeLoadOrder(cur))
		}
	}
	return ""
}

func describeLoadOrder(keys []string) string {
	names := make([]string, len(keys))
	for i, k := range keys {
		k = strings.TrimPrefix(strings.TrimPrefix(k, "pkg:"), "file:")
		names[i] = filepath.Base(k)
	}
	return strings.Join(names, ", ")
}

// jstsInertModule reports whether loading the file at abs runs no code:
// its top-level statements only declare things, and every module it loads
// is a relative file that is inert too. A package, a file that cannot be
// read or parsed, or a path back to avoid counts as running code.
func jstsInertModule(ack *editAcknowledgement, abs string, avoid map[string]bool, seen map[string]bool) bool {
	key := jstsFileKey(abs)
	if avoid[key] {
		return false
	}
	if seen[key] {
		return true
	}
	seen[key] = true
	content, err := os.ReadFile(abs)
	if err != nil {
		return false
	}
	m, err := parseJSTSModule(ack, abs, content, "")
	if err != nil || m.hasError || m.effectOutside(0, 0) != 0 {
		return false
	}
	for ri := range m.refs {
		r := &m.refs[ri]
		if r.typeOnly {
			continue
		}
		res := resolveJSTSSpec(abs, r.spec)
		if res == "" || !jstsInertModule(ack, res, avoid, seen) {
			return false
		}
	}
	return true
}

// jstsModuleKey names the module a specifier in fromAbs loads: its file
// for a relative specifier, else the specifier itself.
func jstsModuleKey(fromAbs, spec string) string {
	if res := resolveJSTSSpec(fromAbs, spec); res != "" {
		return jstsFileKey(res)
	}
	return "pkg:" + spec
}

// jstsFileKey is the key of a file, equal for paths sameJSTSPath matches.
func jstsFileKey(abs string) string {
	abs = filepath.Clean(abs)
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		abs = strings.ToLower(abs)
	}
	return "file:" + abs
}

// sourceImportsTargetBefore reports whether src imports or re-exports
// from tgtAbs before the move.
func sourceImportsTargetBefore(src *jstsModule, srcAbs, tgtAbs string) bool {
	for _, r := range src.refs {
		if res := resolveJSTSSpec(srcAbs, r.spec); res != "" && sameJSTSPath(res, tgtAbs) {
			return true
		}
	}
	return false
}

// importsOtherThan reports whether r still binds or loads something once
// name is taken out of it.
func importsOtherThan(r *jstsRef, name string) bool {
	if r.defaultLocal != "" || r.nsLocal != "" || r.star {
		return true
	}
	if len(r.named) == 0 {
		return !r.hasClause // a side-effect import
	}
	for _, sp := range r.named {
		if sp.name != name {
			return true
		}
	}
	return false
}

// matchLineEndings rewrites b to use CRLF when ref does, and LF otherwise.
func matchLineEndings(ref, b []byte) []byte {
	b = bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n"))
	if bytes.Contains(ref, []byte("\r\n")) {
		b = bytes.ReplaceAll(b, []byte("\n"), []byte("\r\n"))
	}
	return b
}

// skipLineBreak returns the offset after the line break at off, or off when
// there is none.
func skipLineBreak(src []byte, off int) int {
	if off < len(src) && src[off] == '\r' {
		off++
	}
	if off < len(src) && src[off] == '\n' {
		off++
	}
	return off
}

func (s *Server) indexRootForFile(absPath string) string {
	if s.multiIndexer != nil {
		if prefix := s.multiIndexer.RepoForFile(absPath); prefix != "" {
			if idx := s.multiIndexer.GetIndexer(prefix); idx != nil {
				return idx.RootPath()
			}
		}
	}
	if s.indexer != nil {
		return s.indexer.RootPath()
	}
	return ""
}

// jstsCarried is an import binding the moved code uses.
type jstsCarried struct {
	ref    *jstsRef
	kind   string // "default", "*", or the imported name
	local  string
	text   string // the specifier as written, for named bindings
	target string // the module, as the target file will name it
	module string // resolved file, or the bare specifier
}

func moveRefusal(format string, args ...any) *mcp.CallToolResult {
	return mcp.NewToolResultError(fmt.Sprintf(format, args...))
}

// moveJSTSSymbol moves a top-level declaration between two ES module files
// and rewrites the relative imports and re-exports of it.
func (s *Server) moveJSTSSymbol(ctx context.Context, req mcp.CallToolRequest, node *graph.Node, targetFileArg string, dryRun bool) (*mcp.CallToolResult, error) {
	id, name := node.ID, node.Name
	if name == "" {
		return moveRefusal("symbol has no name: %s", id), nil
	}
	switch node.Kind {
	case graph.KindFunction, graph.KindType, graph.KindInterface, graph.KindVariable, graph.KindConstant:
	default:
		return moveRefusal("unsupported symbol kind for move: %s", node.Kind), nil
	}
	srcAbs, err := s.resolveNodePath(ctx, node)
	if err != nil {
		return moveRefusal("%v", err), nil
	}
	tgtAbs, tgtRel, err := s.resolveFilePath(ctx, targetFileArg)
	if err != nil {
		return moveRefusal("%v", err), nil
	}
	srcAbs, tgtAbs = filepath.Clean(srcAbs), filepath.Clean(tgtAbs)
	if sameJSTSPath(srcAbs, tgtAbs) {
		return moveRefusal("target_file is the same as the source file"), nil
	}
	if !isJSTSModulePath(tgtAbs) {
		s.noteAcknowledgementParser(ctx, "unsupported_non_go_move")
		return moveRefusal("unsupported language: target_file must be a TypeScript or JavaScript ES module (.ts, .tsx, .mts, .js, .jsx or .mjs), got %q", targetFileArg), nil
	}
	if isTypeScriptPath(srcAbs) && !isTypeScriptPath(tgtAbs) {
		return moveRefusal("cannot move TypeScript code into a JavaScript file (%s)", targetFileArg), nil
	}
	srcRel := s.repoRelative(srcAbs)

	s.noteAcknowledgementParser(ctx, "explicit_tree_sitter_parser_calls")
	ack := editAcknowledgementFrom(ctx, s)

	srcContent, err := s.readFileWithinRepo(ctx, srcAbs)
	if err != nil {
		return moveRefusal("could not read source file: %v", err), nil
	}
	src, err := parseJSTSModule(ack, srcAbs, srcContent, name)
	if err != nil {
		return moveRefusal("%v", err), nil
	}
	if src.hasError {
		return moveRefusal("%s has syntax errors; fix them before moving %s", srcRel, name), nil
	}
	decl := src.decls[name]
	switch {
	case src.defaultName == name || (decl != nil && decl.isDefault):
		return moveRefusal("%s is the default export of %s; move_symbol does not move default exports yet", name, srcRel), nil
	case decl == nil:
		return moveRefusal("could not find a top-level declaration of %s in %s", name, srcRel), nil
	case decl.count > 1:
		return moveRefusal("%s is declared more than once in %s (overloads or declaration merging); move_symbol does not move those yet", name, srcRel), nil
	case !decl.single:
		return moveRefusal("%s is declared together with other names in %s; split the declaration first", name, srcRel), nil
	case !decl.lineStart:
		return moveRefusal("%s shares a line with other code in %s; put it on its own line first", name, srcRel), nil
	case src.exportAssign:
		return moveRefusal("%s uses `export =`; move_symbol supports ES module exports only", srcRel), nil
	case src.localExports[name]:
		return moveRefusal("%s is exported through an export list in %s; export the declaration itself first", name, srcRel), nil
	}
	if src.focusHasJSX {
		switch strings.ToLower(filepath.Ext(tgtAbs)) {
		case ".ts", ".mts":
			return moveRefusal("%s contains JSX, which %s cannot hold; use a .tsx target", name, targetFileArg), nil
		}
	}

	tgtContent, tgtExists, err := s.readGoFileIfExists(ctx, tgtAbs)
	if err != nil {
		return moveRefusal("%v", err), nil
	}
	tgt := &jstsModule{abs: tgtAbs, decls: map[string]*jstsDecl{}, localExports: map[string]bool{}, idents: map[string]int{}, valueIdents: map[string]int{}, qualified: map[string]bool{}, quote: src.quote, semicolons: src.semicolons, lastImportEnd: -1}
	if tgtExists {
		tgt, err = parseJSTSModule(ack, tgtAbs, tgtContent, "")
		if err != nil {
			return moveRefusal("%v", err), nil
		}
		if tgt.hasError {
			return moveRefusal("%s has syntax errors; fix them before moving %s", targetFileArg, name), nil
		}
		if len(tgt.refs) == 0 {
			tgt.quote, tgt.semicolons = src.quote, src.semicolons
		}
	}
	if tgt.decls[name] != nil || tgt.defaultName == name {
		return moveRefusal("%s already declares %s", targetFileArg, name), nil
	}
	if tgtExists {
		for _, d := range src.directives {
			if d != "use strict" && !slices.Contains(tgt.directives, d) {
				return moveRefusal("%s starts with '%s' and %s does not; add it to the target first", srcRel, d, targetFileArg), nil
			}
		}
	}
	srcDir, tgtDir := filepath.Dir(srcAbs), filepath.Dir(tgtAbs)
	refersToSource := func(fromAbs, spec string) bool {
		res := resolveJSTSSpec(fromAbs, spec)
		return res != "" && sameJSTSPath(res, srcAbs)
	}

	// A declaration that runs code when its module loads would run it for
	// different files once it moves.
	if line := src.effectWithin(decl.start, decl.end); line != 0 {
		return moveRefusal("%s runs code when %s loads (line %d), so moving it would change which files run that code; move_symbol moves declarations that only define things", name, srcRel, line), nil
	}

	// What the moved code uses from the source file.
	var carried []jstsCarried
	var fromSource []string
	// Import bindings the moved code uses, including ones that resolve
	// to the target; any the source stops using are dropped from it.
	movedImports := map[string]bool{}
	// Names the moved code uses that the target declares.
	var fromTarget []string
	for _, ref := range slices.Sorted(func(yield func(string) bool) {
		for k := range src.focusIdents {
			if !yield(k) {
				return
			}
		}
	}) {
		if ref == name {
			continue
		}
		if r, k, kind := src.binding(ref); r != nil {
			movedImports[ref] = true
			c := jstsCarried{ref: r, kind: kind, local: ref, target: rebaseSpec(srcDir, tgtDir, r.spec), module: r.spec}
			if k >= 0 {
				c.text = string(srcContent[r.named[k].start:r.named[k].end])
			}
			if res := resolveJSTSSpec(srcAbs, r.spec); res != "" {
				c.module = res
				if sameJSTSPath(res, tgtAbs) {
					fromTarget = append(fromTarget, ref)
					continue // the target declares it
				}
			}
			carried = append(carried, c)
			continue
		}
		if d := src.decls[ref]; d != nil {
			if !d.exported && !src.localExports[ref] {
				return moveRefusal("%s uses %s, which %s does not export; export %s or move it as well", name, ref, srcRel, ref), nil
			}
			fromSource = append(fromSource, ref)
		}
	}

	// The source without the declaration.
	srcCut := spliceOutRange(srcContent, decl.start, decl.end)
	after, err := parseJSTSModule(ack, srcAbs, srcCut, "")
	if err != nil {
		return moveRefusal("%v", err), nil
	}
	sourceStillUses := after.idents[name] > 0
	if sourceStillUses && !decl.exported {
		return moveRefusal("%s still uses %s, which is not exported; export it first so the source can import it from %s", srcRel, name, targetFileArg), nil
	}
	sourceImportsTarget := sourceStillUses || sourceImportsTargetBefore(src, srcAbs, tgtAbs)
	if len(fromSource) > 0 && sourceImportsTarget {
		return moveRefusal("moving %s would make %s and %s import each other (it uses %s); move those as well or break the cycle first", name, srcRel, targetFileArg, strings.Join(fromSource, ", ")), nil
	}
	// A new import cycle changes which of the two files finishes loading
	// first, and with it what each sees at load time.
	if sourceStillUses && !sourceImportsTargetBefore(src, srcAbs, tgtAbs) {
		for ri := range tgt.refs {
			r := &tgt.refs[ri]
			if refersToSource(tgtAbs, r.spec) && importsOtherThan(r, name) {
				return moveRefusal("moving %s would make %s and %s import each other (%s still uses %s, and %s imports from %s); break the cycle first", name, srcRel, targetFileArg, srcRel, name, targetFileArg, srcRel), nil
			}
		}
	}
	carriedLocal := map[string]bool{}
	for _, c := range carried {
		carriedLocal[c.local] = true
	}
	// Imports the move leaves unused. A statement that goes whole may have
	// been the source's only load of its module, so a file that loads only
	// the source would stop evaluating that module.
	type pruned struct {
		ref          *jstsRef
		drop         map[int]bool
		othersUnused bool
		whole        bool
	}
	var prunes []pruned
	for ri := range after.refs {
		r := &after.refs[ri]
		if r.isExport {
			continue
		}
		drop := map[int]bool{}
		for k, sp := range r.named {
			if movedImports[sp.local()] && after.idents[sp.local()] == 0 {
				drop[k] = true
			}
		}
		othersUnused := (r.defaultLocal == "" || (movedImports[r.defaultLocal] && after.idents[r.defaultLocal] == 0)) &&
			(r.nsLocal == "" || (movedImports[r.nsLocal] && after.idents[r.nsLocal] == 0))
		whole := (len(r.named) == 0 && r.bindings() > 0 && othersUnused) ||
			(len(drop) > 0 && len(drop) == len(r.named) && (r.bindings() == len(r.named) || othersUnused))
		prunes = append(prunes, pruned{ref: r, drop: drop, othersUnused: othersUnused, whole: whole})
	}
	goesWhole := map[*jstsRef]bool{}
	for _, pr := range prunes {
		goesWhole[pr.ref] = pr.whole
	}
	// Modules the source still loads for certain after the move.
	stillLoaded := map[string]bool{}
	for ri := range after.refs {
		r := &after.refs[ri]
		if !r.isExport && !goesWhole[r] && after.loadsAtRuntime(r) {
			stillLoaded[jstsModuleKey(srcAbs, r.spec)] = true
		}
	}
	tgtKey := jstsFileKey(tgtAbs)
	if sourceStillUses && !decl.typeOnly && (!isTypeScriptPath(srcAbs) || after.valueIdents[name] > 0) {
		stillLoaded[tgtKey] = true
	}
	var srcEdits []jstsEdit
	for _, pr := range prunes {
		r := pr.ref
		if !pr.whole {
			srcEdits = append(srcEdits, removeSpecs(srcCut, r, pr.drop, pr.othersUnused)...)
			continue
		}
		key := jstsModuleKey(srcAbs, r.spec)
		if r.typeOnly || stillLoaded[key] {
			srcEdits = append(srcEdits, removeStatement(srcCut, r.start, r.end))
			continue
		}
		if !src.loadsAtRuntime(r) {
			return moveRefusal("%s imports %q only for %s, and whether TypeScript keeps that import at runtime depends on compiler settings move_symbol cannot see; use `import type` if it is only for types, or move it by hand", srcRel, r.spec, name), nil
		}
		// Keep the module evaluating, in the same place.
		stillLoaded[key] = true
		bare := "import " + string(srcCut[r.specStart:r.specEnd])
		if srcCut[r.end-1] == ';' {
			bare += ";"
		}
		srcEdits = append(srcEdits, jstsEdit{start: r.start, end: r.end, text: bare})
	}
	if sourceStillUses {
		oldSpec, oldRes := after.styleSpec()
		spec := specFor(srcAbs, tgtAbs, oldSpec, oldRes)
		srcEdits = append(srcEdits, addImport(after, spec, tgtAbs, decl.typeOnly, name, srcEdits)...)
	}
	newSrcContent, err := applyJSTSEdits(srcCut, srcEdits)
	if err != nil {
		return moveRefusal("%v", err), nil
	}
	newSrcContent = tidyBlankLines(srcContent, newSrcContent)

	// The target with the declaration.
	var tgtEdits []jstsEdit
	busy := map[*jstsRef]bool{}
	for ri := range tgt.refs {
		r := &tgt.refs[ri]
		if !refersToSource(tgtAbs, r.spec) {
			continue
		}
		if r.requireForm {
			return moveRefusal("%s loads %s with require; move_symbol supports ES module imports only", targetFileArg, srcRel), nil
		}
		if r.star && r.isExport {
			return moveRefusal("%s re-exports every name of %s with `export *`; move_symbol does not rewrite those yet", targetFileArg, srcRel), nil
		}
		if r.nsLocal != "" && tgt.qualified[r.nsLocal+"."+name] {
			return moveRefusal("%s uses %s through the namespace import %s; move_symbol does not rewrite namespace imports yet", targetFileArg, name, r.nsLocal), nil
		}
		drop := map[int]bool{}
		for k, sp := range r.named {
			if sp.name != name {
				continue
			}
			if r.isExport {
				return moveRefusal("%s re-exports %s from %s; it would export its own declaration after the move, so remove the re-export first", targetFileArg, name, srcRel), nil
			}
			if sp.alias != "" {
				return moveRefusal("%s imports %s as %s; rename the import first", targetFileArg, name, sp.alias), nil
			}
			drop[k] = true
		}
		if len(drop) > 0 {
			busy[r] = true
			tgtEdits = append(tgtEdits, removeSpecs(tgtContent, r, drop, false)...)
		}
	}
	for local := range carriedLocal {
		if r, _, _ := tgt.binding(local); r != nil {
			c := carriedFor(carried, local)
			res := resolveJSTSSpec(tgtAbs, r.spec)
			same := (res != "" && sameJSTSPath(res, c.module)) || (res == "" && r.spec == c.module)
			if !same {
				return moveRefusal("%s already imports a different %s; rename one of them first", targetFileArg, local), nil
			}
		} else if tgt.decls[local] != nil {
			return moveRefusal("%s already declares a different %s; rename one of them first", targetFileArg, local), nil
		}
	}
	var header []string
	addToTarget := func(module, spec string, typeOnly bool, clause string, specText string) {
		if specText != "" {
			for ri := range tgt.refs {
				r := &tgt.refs[ri]
				if busy[r] || r.isExport || r.typeOnly != typeOnly || r.nsLocal != "" || (!r.hasClause && r.defaultLocal == "") {
					continue
				}
				res := resolveJSTSSpec(tgtAbs, r.spec)
				if (res != "" && sameJSTSPath(res, module)) || (res == "" && r.spec == module) {
					tgtEdits = append(tgtEdits, addSpec(tgtContent, r, specText))
					busy[r] = true
					return
				}
			}
		}
		header = append(header, tgt.importLine(false, typeOnly, clause, spec))
	}
	for _, c := range carried {
		if r, _, _ := tgt.binding(c.local); r != nil {
			continue // already imported from the same module
		}
		switch c.kind {
		case "default":
			addToTarget(c.module, c.target, c.ref.typeOnly, c.local, "")
		case "*":
			addToTarget(c.module, c.target, c.ref.typeOnly, "* as "+c.local, "")
		default:
			addToTarget(c.module, c.target, c.ref.typeOnly, "{ "+c.text+" }", c.text)
		}
	}
	if len(fromSource) > 0 {
		oldSpec, oldRes := tgt.styleSpec()
		if !tgtExists {
			oldSpec, oldRes = src.styleSpec()
		}
		spec := specFor(tgtAbs, srcAbs, oldSpec, oldRes)
		for _, n := range fromSource {
			if r, _, _ := tgt.binding(n); r != nil {
				continue
			}
			addToTarget(srcAbs, spec, src.decls[n].typeOnly, "{ "+n+" }", n)
		}
	}
	snippet := string(srcContent[decl.start:decl.end])
	var newTgtContent []byte
	targetCreated := !tgtExists
	// A target that already uses the name needs the declaration above
	// those uses, unless it is hoisted or erased.
	early := tgtExists && !decl.hoisted && !decl.typeOnly && tgt.idents[name] > 0
	if early && len(fromTarget) > 0 {
		return moveRefusal("%s already uses %s, so it has to be declared near the top of %s, but it uses %s, declared further down; reorder %s first", targetFileArg, name, targetFileArg, strings.Join(fromTarget, ", "), targetFileArg), nil
	}
	if early {
		at, after := tgt.insertPoint()
		text := ""
		if len(header) > 0 {
			text = strings.Join(header, "\n") + "\n\n"
		} else if after {
			text = "\n"
		}
		text += snippet + "\n\n"
		tgtEdits = append(tgtEdits, jstsEdit{start: at, end: at, text: text})
		edited, err := applyJSTSEdits(tgtContent, tgtEdits)
		if err != nil {
			return moveRefusal("%v", err), nil
		}
		newTgtContent = tidyBlankLines(tgtContent, edited)
	} else if tgtExists {
		if len(header) > 0 {
			at, after := tgt.insertPoint()
			text := strings.Join(header, "\n") + "\n"
			if !after {
				text += "\n"
			} else if at == len(tgtContent) && (at == 0 || tgtContent[at-1] != '\n') {
				text = "\n" + strings.TrimSuffix(text, "\n")
			}
			tgtEdits = append(tgtEdits, jstsEdit{start: at, end: at, text: text})
		}
		edited, err := applyJSTSEdits(tgtContent, tgtEdits)
		if err != nil {
			return moveRefusal("%v", err), nil
		}
		edited = tidyBlankLines(tgtContent, edited)
		trimmed := bytes.TrimRight(edited, "\r\n")
		var b bytes.Buffer
		b.Write(trimmed)
		if len(trimmed) > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(snippet)
		b.WriteString("\n")
		newTgtContent = b.Bytes()
	} else {
		var b strings.Builder
		for _, d := range src.directives {
			if d == "use strict" {
				continue
			}
			b.WriteString(src.directiveLine(d))
			b.WriteString("\n")
		}
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		if len(header) > 0 {
			b.WriteString(strings.Join(header, "\n"))
			b.WriteString("\n\n")
		}
		b.WriteString(snippet)
		b.WriteString("\n")
		newTgtContent = []byte(b.String())
	}
	// The snippet carries the source's line endings; use the target's, or
	// the source's for a new file.
	eolRef := srcContent
	if tgtExists {
		eolRef = tgtContent
	}
	newTgtContent = matchLineEndings(eolRef, newTgtContent)

	// Whether loading the target after the move runs nothing and loads
	// nothing, so that where a file loads it cannot matter.
	tgtFree := false
	var tgtAfter *jstsModule
	if !decl.typeOnly {
		tgtAfter, err = parseJSTSModule(ack, tgtAbs, newTgtContent, "")
		if err != nil {
			return moveRefusal("%v", err), nil
		}
		tgtFree = tgtAfter.effectOutside(0, 0) == 0 && len(jstsLoadOrder(tgtAfter, false, "")) == 0
	}
	// An existing target that starts loading a module runs that module for
	// every file that loads the target, maybe before the source would have.
	// Allow it only for a module shown to run nothing.
	if tgtExists && tgtAfter != nil {
		had := map[string]bool{}
		for _, k := range jstsLoadOrder(tgt, false, "") {
			had[k] = true
		}
		avoid := map[string]bool{jstsFileKey(srcAbs): true, jstsFileKey(tgtAbs): true}
		for ri := range tgtAfter.refs {
			r := &tgtAfter.refs[ri]
			if r.typeOnly || had[jstsModuleKey(tgtAbs, r.spec)] {
				continue
			}
			res := resolveJSTSSpec(tgtAbs, r.spec)
			if res == "" || !jstsInertModule(ack, res, avoid, map[string]bool{}) {
				return moveRefusal("moving %s would make %s load %q, which runs code when it loads or which move_symbol cannot check, so files that load %s would run it earlier; import it in %s first", name, targetFileArg, r.spec, targetFileArg, targetFileArg), nil
			}
		}
	}
	// The source's own load order: it may gain an import of the target.
	if !decl.typeOnly {
		srcAfter, err := parseJSTSModule(ack, srcAbs, newSrcContent, "")
		if err != nil {
			return moveRefusal("%v", err), nil
		}
		if why := loadOrderChange(src, srcAfter, srcAbs, tgtAbs, true); why != "" {
			return moveRefusal("moving %s would change how %s loads its modules: %s", name, srcRel, why), nil
		}
	}

	// The first file that would load the target for the first time.
	newTargetLoadBy := ""
	if sourceStillUses && !decl.typeOnly && !sourceImportsTargetBefore(src, srcAbs, tgtAbs) {
		newTargetLoadBy = srcRel
	}

	// Files that import the name from the source.
	candidates := map[string]bool{}
	graphImporters := map[string]bool{}
	usages := s.engineFor(ctx).FindUsages(id)
	for _, edge := range usages.Edges {
		from := nodeFromUsages(usages.Nodes, edge.From)
		if from == nil || !isJSTSSourcePath(from.FilePath) {
			continue
		}
		abs, rerr := s.resolveNodePath(ctx, from)
		if rerr != nil {
			continue
		}
		abs = filepath.Clean(abs)
		if sameJSTSPath(abs, srcAbs) || sameJSTSPath(abs, tgtAbs) {
			continue
		}
		candidates[abs] = true
		if edge.Kind == graph.EdgeImports || edge.Kind == graph.EdgeReExports {
			graphImporters[abs] = true
		}
	}
	stem := strings.TrimSuffix(filepath.Base(srcAbs), filepath.Ext(srcAbs))
	if strings.EqualFold(stem, "index") {
		stem = filepath.Base(srcDir)
	}
	if root := s.indexRootForFile(srcAbs); root != "" {
		_ = filepath.WalkDir(root, func(p string, d os.DirEntry, werr error) error {
			if werr != nil {
				return nil
			}
			if d.IsDir() {
				if p != root && (d.Name() == "node_modules" || strings.HasPrefix(d.Name(), ".")) {
					return filepath.SkipDir
				}
				return nil
			}
			if !isJSTSSourcePath(p) {
				return nil
			}
			abs := filepath.Clean(p)
			if sameJSTSPath(abs, srcAbs) || sameJSTSPath(abs, tgtAbs) || candidates[abs] {
				return nil
			}
			if content, rerr := os.ReadFile(abs); rerr == nil && bytes.Contains(content, []byte(stem)) {
				candidates[abs] = true
			}
			return nil
		})
	}
	for _, m := range []*jstsModule{tgt, after} {
		for _, spec := range m.dynamic {
			if refersToSource(m.abs, spec) {
				return moveRefusal("%s loads %s with import() or require(); move_symbol does not rewrite those yet", s.repoRelative(m.abs), srcRel), nil
			}
		}
	}

	var callerEdits []moveCallerEdit
	totalRewritten := 0
	for _, abs := range slices.Sorted(func(yield func(string) bool) {
		for k := range candidates {
			if !yield(k) {
				return
			}
		}
	}) {
		rel := s.repoRelative(abs)
		content, rerr := s.readFileWithinRepo(ctx, abs)
		if rerr != nil {
			return moveRefusal("could not read %s: %v", rel, rerr), nil
		}
		m, perr := parseJSTSModule(ack, abs, content, "")
		if perr != nil {
			return moveRefusal("%v", perr), nil
		}
		for _, spec := range m.dynamic {
			if refersToSource(abs, spec) {
				return moveRefusal("%s loads %s with import() or require(); move_symbol does not rewrite those yet", rel, srcRel), nil
			}
		}
		edits, rewritten, handled, newLoad, refusal := rewriteJSTSImporter(m, rel, srcAbs, tgtAbs, srcRel, name, decl.typeOnly, tgtFree)
		if refusal != "" {
			return moveRefusal("%s", refusal), nil
		}
		if newLoad && newTargetLoadBy == "" {
			newTargetLoadBy = rel
		}
		if graphImporters[abs] && !handled {
			return moveRefusal("%s imports %s through a path alias or a package name; move_symbol rewrites relative imports only", rel, name), nil
		}
		if len(edits) == 0 {
			continue
		}
		newContent, aerr := applyJSTSEdits(content, edits)
		if aerr != nil {
			return moveRefusal("%v", aerr), nil
		}
		newContent = tidyBlankLines(content, newContent)
		if !decl.typeOnly {
			after, perr := parseJSTSModule(ack, abs, newContent, "")
			if perr != nil {
				return moveRefusal("%v", perr), nil
			}
			if why := loadOrderChange(m, after, srcAbs, tgtAbs, tgtFree); why != "" {
				return moveRefusal("moving %s would change how %s loads its modules: %s; move_symbol refuses rather than change which code runs first", name, rel, why), nil
			}
		}
		callerEdits = append(callerEdits, moveCallerEdit{
			absPath:       abs,
			origContent:   content,
			newContent:    newContent,
			rewriteResult: callerRewriteResult{references: rewritten, importAdded: true, importRemoved: true},
			role:          roleForMode(callerThirdPartyRewrite),
		})
		totalRewritten += rewritten
	}

	// A file that did not load the target before runs its top-level code
	// after the move. Allow that only when the target is shown to run none.
	if newTargetLoadBy != "" && tgtExists {
		if why := targetLoadEffect(tgt, src, srcAbs, tgtAbs); why != "" {
			return moveRefusal("%s would start loading %s, which %s; move_symbol refuses rather than change which code runs for %s", newTargetLoadBy, targetFileArg, why, newTargetLoadBy), nil
		}
	}

	linksPending := s.multiIndexer.StartupLinksPending()
	var quiet reindexSnapshot
	if !dryRun {
		snapshot, refusal, err := s.referenceReadGate(ctx, &req)
		if err != nil {
			return nil, err
		}
		if refusal != nil {
			return refusal, nil
		}
		quiet = snapshot
		if parked := s.parkedReferences([]*graph.Node{node}); len(parked) > 0 {
			return pendingRebindRefusal(parked), nil
		}
	}
	return s.commitMove(ctx, req, moveCommit{
		id:             id,
		node:           node,
		srcAbs:         srcAbs,
		tgtAbs:         tgtAbs,
		tgtRel:         tgtRel,
		srcContent:     srcContent,
		newSrcContent:  newSrcContent,
		tgtContent:     tgtContent,
		newTgtContent:  newTgtContent,
		tgtExists:      tgtExists,
		targetCreated:  targetCreated,
		callerEdits:    callerEdits,
		totalRewritten: totalRewritten,
		dryRun:         dryRun,
		linksPending:   linksPending,
		quiet:          quiet,
		fields:         map[string]any{"language": node.Language},
	})
}

func carriedFor(carried []jstsCarried, local string) jstsCarried {
	for _, c := range carried {
		if c.local == local {
			return c
		}
	}
	return jstsCarried{}
}

func (m *jstsModule) directiveLine(d string) string {
	line := string(m.quote) + d + string(m.quote)
	if m.semicolons {
		line += ";"
	}
	return line
}

// addImport adds `import { name } from spec` to m: into an import of the same
// file when there is one that no other edit touches, else as a new line.
func addImport(m *jstsModule, spec, toAbs string, typeOnly bool, name string, pending []jstsEdit) []jstsEdit {
	touched := func(r *jstsRef) bool {
		for _, e := range pending {
			if e.start < r.end && e.end > r.start {
				return true
			}
		}
		return false
	}
	for ri := range m.refs {
		r := &m.refs[ri]
		if r.isExport || r.typeOnly != typeOnly || r.nsLocal != "" || (!r.hasClause && r.defaultLocal == "") || touched(r) {
			continue
		}
		if res := resolveJSTSSpec(m.abs, r.spec); res != "" && sameJSTSPath(res, toAbs) {
			return []jstsEdit{addSpec(m.src, r, name)}
		}
	}
	line := m.importLine(false, typeOnly, "{ "+name+" }", spec)
	at, afterStmt := m.insertPoint()
	switch {
	case !afterStmt:
		return []jstsEdit{{start: at, end: at, text: line + "\n\n"}}
	case at == len(m.src) && (at == 0 || m.src[at-1] != '\n'):
		return []jstsEdit{{start: at, end: at, text: "\n" + line}}
	default:
		return []jstsEdit{{start: at, end: at, text: line + "\n"}}
	}
}

// rewriteJSTSImporter points the imports and re-exports of name in m from
// the source file to the target file. handled reports whether m refers to the
// source at all; a non-empty refusal stops the move.
func rewriteJSTSImporter(m *jstsModule, rel, srcAbs, tgtAbs, srcRel, name string, typeDecl, tgtFree bool) (edits []jstsEdit, rewritten int, handled bool, newTargetLoad bool, refusal string) {
	type move struct {
		ref  *jstsRef
		text string
	}
	var moves []move
	busy := map[*jstsRef]bool{}

	// A statement that carries only the moved name is pointed at the
	// target. If it was the file's only runtime load of the source, the
	// source would stop being evaluated for this file, so a bare import of
	// the source stays in its place.
	onlyName := func(r *jstsRef) bool {
		n := 0
		for _, sp := range r.named {
			if sp.name == name {
				n++
			}
		}
		return n > 0 && n == r.bindings() && n == len(r.named)
	}
	// The file's first runtime load of the source decides when the source
	// evaluates, since modules load in the order of their import and
	// re-export statements. If that statement carries only the moved name,
	// a bare import keeps the load in its place, unless the next load of
	// the source that survives the move follows with no other module
	// loaded in between. A statement that also carries only the moved name
	// is rewritten to load the target instead, so it does not count.
	// The file's first runtime load of the target. The moved name joins
	// or follows it, so the target keeps loading where it did.
	var firstTarget *jstsRef
	for ri := range m.refs {
		r := &m.refs[ri]
		if res := resolveJSTSSpec(m.abs, r.spec); res != "" && sameJSTSPath(res, tgtAbs) && !r.typeOnly {
			firstTarget = r
			break
		}
	}
	keepLoad := false
	loadsSource := func(r *jstsRef) bool {
		res := resolveJSTSSpec(m.abs, r.spec)
		return res != "" && sameJSTSPath(res, srcAbs) && !r.typeOnly
	}
	for ri := range m.refs {
		r := &m.refs[ri]
		if !loadsSource(r) {
			continue
		}
		if !onlyName(r) || typeDecl {
			break
		}
		keepLoad = true
		for rj := ri + 1; rj < len(m.refs); rj++ {
			o := &m.refs[rj]
			// Dropping the bare import is safe only if loading the target
			// first changes nothing: the file already loads it, or it
			// loads and runs nothing of its own.
			if loadsSource(o) && !onlyName(o) && (tgtFree || firstTarget != nil) {
				keepLoad = false
				break
			}
			if !o.typeOnly {
				break // another module loads first
			}
		}
		break
	}
	// Whether the file already loads the target at runtime; if not, a
	// value import of the moved name starts loading it.
	loadsTarget := false
	for ri := range m.refs {
		r := &m.refs[ri]
		if res := resolveJSTSSpec(m.abs, r.spec); res != "" && sameJSTSPath(res, tgtAbs) && !r.typeOnly {
			loadsTarget = true
		}
	}
	for ri := range m.refs {
		r := &m.refs[ri]
		res := resolveJSTSSpec(m.abs, r.spec)
		if res == "" || !sameJSTSPath(res, srcAbs) {
			continue
		}
		handled = true
		if r.requireForm {
			return nil, 0, true, false, fmt.Sprintf("%s loads %s with require; move_symbol supports ES module imports only", rel, srcRel)
		}
		if r.star {
			return nil, 0, true, false, fmt.Sprintf("%s re-exports every name of %s with `export *`; move_symbol does not rewrite those yet", rel, srcRel)
		}
		if r.nsLocal != "" && m.qualified[r.nsLocal+"."+name] {
			return nil, 0, true, false, fmt.Sprintf("%s uses %s through the namespace import %s; move_symbol does not rewrite namespace imports yet", rel, name, r.nsLocal)
		}
		drop := map[int]bool{}
		for k, sp := range r.named {
			if sp.name == name {
				drop[k] = true
				moves = append(moves, move{ref: r, text: string(m.src[sp.start:sp.end])})
			}
		}
		if len(drop) == 0 {
			continue
		}
		rewritten += len(drop)
		newSpec := specFor(m.abs, tgtAbs, r.spec, srcAbs)
		if len(drop) == r.bindings() && len(drop) == len(r.named) {
			bare := ""
			if keepLoad && !r.typeOnly {
				local := ""
				for k := range drop {
					local = r.named[k].local()
				}
				if isTypeScriptPath(m.abs) && !r.isExport && m.valueIdents[local] == 0 {
					// TypeScript drops an import used only as a type unless
					// verbatimModuleSyntax is set, so whether this file
					// loads the source depends on the project's settings.
					return nil, 0, true, false, fmt.Sprintf("%s imports %s from %s but uses it only as a type, so whether it loads %s depends on the TypeScript settings; use `import type` or move it by hand", rel, name, srcRel, srcRel)
				}
				q := string(m.src[r.specStart])
				bare = "import " + q + r.spec + q
				if m.semicolons {
					bare += ";"
				}
				keepLoad = false
			}
			// The statement only carries the moved name: point it at the
			// target, unless the file already has a statement to merge into.
			if into := mergeTarget(m, r, tgtAbs, busy); into != nil {
				busy[into] = true
				if bare != "" {
					edits = append(edits, jstsEdit{start: r.start, end: r.end, text: bare})
				} else {
					edits = append(edits, removeStatement(m.src, r.start, r.end))
				}
				for _, mv := range moves[len(moves)-len(drop):] {
					edits = append(edits, addSpec(m.src, into, mv.text))
				}
			} else {
				newTargetLoad = newTargetLoad || (!typeDecl && !r.typeOnly && !loadsTarget)
				q := string(m.src[r.specStart])
				stmt := string(m.src[r.start:r.specStart]) + q + newSpec + q + string(m.src[r.specEnd:r.end])
				switch {
				case firstTarget != nil && firstTarget.start > r.start:
					// The target first loads further down; load it there.
					if bare != "" {
						edits = append(edits, jstsEdit{start: r.start, end: r.end, text: bare})
					} else {
						edits = append(edits, removeStatement(m.src, r.start, r.end))
					}
					edits = append(edits, insertAfterStatement(m.src, firstTarget.end, stmt))
				case bare != "":
					edits = append(edits, jstsEdit{start: r.start, end: r.end, text: bare + "\n" + stmt})
				default:
					edits = append(edits, jstsEdit{start: r.specStart, end: r.specEnd, text: q + newSpec + q})
				}
			}
			busy[r] = true
			continue
		}
		busy[r] = true
		edits = append(edits, removeSpecs(m.src, r, drop, false)...)
		var texts []string
		for _, mv := range moves[len(moves)-len(drop):] {
			texts = append(texts, mv.text)
		}
		if into := mergeTarget(m, r, tgtAbs, busy); into != nil {
			busy[into] = true
			for _, t := range texts {
				edits = append(edits, addSpec(m.src, into, t))
			}
			continue
		}
		newTargetLoad = newTargetLoad || (!typeDecl && !r.typeOnly && !loadsTarget)
		q := m.quote
		m.quote = m.src[r.specStart]
		line := m.importLine(r.isExport, r.typeOnly, "{ "+strings.Join(texts, ", ")+" }", newSpec)
		m.quote = q
		after := r.end
		if firstTarget != nil && firstTarget.start > r.start && !r.typeOnly {
			after = firstTarget.end // the target first loads further down
		}
		edits = append(edits, insertAfterStatement(m.src, after, line))
	}
	return edits, rewritten, handled, newTargetLoad, ""
}

// insertAfterStatement inserts line on its own line after the statement
// that ends at end.
func insertAfterStatement(src []byte, end int, line string) jstsEdit {
	at := end
	for at < len(src) && src[at] != '\n' {
		at++
	}
	if at < len(src) {
		return jstsEdit{start: at + 1, end: at + 1, text: line + "\n"}
	}
	return jstsEdit{start: at, end: at, text: "\n" + line}
}

// mergeTarget returns a statement of m that already refers to the target in
// the same way as r (import or export, type-only or not), if one exists.
func mergeTarget(m *jstsModule, r *jstsRef, tgtAbs string, busy map[*jstsRef]bool) *jstsRef {
	for ri := range m.refs {
		o := &m.refs[ri]
		if o == r || busy[o] || o.isExport != r.isExport || o.typeOnly != r.typeOnly || o.star || o.requireForm || o.nsLocal != "" {
			continue
		}
		if !o.hasClause && (o.defaultLocal == "" || o.isExport) {
			continue
		}
		if res := resolveJSTSSpec(m.abs, o.spec); res != "" && sameJSTSPath(res, tgtAbs) {
			return o
		}
	}
	return nil
}
