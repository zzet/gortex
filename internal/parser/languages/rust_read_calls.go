package languages

import (
	"math"
	"strconv"
	"strings"

	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

type rustReaderKind uint8

const (
	rustRead rustReaderKind = iota + 1
	rustBufRead
)

type rustReadOperation uint8

const (
	rustReadOperationRead rustReadOperation = 1 << iota
	rustReadOperationFill
)

type rustReadValue struct {
	kind      rustReaderKind
	param     int    // original borrowed parameter (or -1 for a concrete local)
	typ       string // concrete std::io::Read implementor
	adapter   bool   // receiver is a proven standard-library wrapper
	bufReader bool   // fill_buf ultimately calls Read::read via BufReader
}

// A bare BufRead (including Take<BufRead>) forwards fill_buf/consume, not
// Read::read. Keep that requirement in the helper summary until a caller
// proves a standard BufReader, which does fill its buffer through read.
func (v rustReadValue) forwarded(op rustReadOperation) rustReadOperation {
	if v.kind == 0 {
		return 0
	}
	if v.kind != rustBufRead {
		return op &^ rustReadOperationFill
	}
	if v.bufReader && op&rustReadOperationFill != 0 {
		return op&^rustReadOperationFill | rustReadOperationRead
	}
	return op
}

type rustReadFunction struct {
	body             *sitter.Node
	params           map[string]rustReadValue
	shadow           map[string]bool
	unstable         map[string]bool
	opaqueLimitScope bool
}

// Model the borrowed std::io adapters whose read operations delegate to the
// original reader. Record which parameters a local function reads, then bind
// its concrete callers. Passing a value to a Read bound alone is not evidence
// of a read. Arbitrary methods, assignments and nested shadowing are not
// treated as moves or standard-library operations.
func (m rustStdModule) emitReadDelegation(emit func(*sitter.Node, string, string)) {
	functions := map[string]*rustReadFunction{}
	for name, fn := range m.funcs {
		body, params := fn.ChildByFieldName("body"), fn.ChildByFieldName("parameters")
		if body == nil || params == nil {
			continue
		}
		info := &rustReadFunction{body: body, params: map[string]rustReadValue{}, shadow: m.fnShadow(fn), unstable: map[string]bool{}}
		var i int
		for p := range params.NamedChildren() {
			if p.Type() != "parameter" {
				continue
			}
			if ident := p.ChildByFieldName("pattern"); ident != nil && ident.Type() == "identifier" {
				if kind := m.borrowedReader(m.text(p.ChildByFieldName("type"))); kind != 0 {
					info.params[m.text(ident)] = rustReadValue{kind: kind, param: i}
				}
			}
			i++
		}
		walkRustNodes(body, func(n *sitter.Node) bool {
			switch n.Type() {
			case "assignment_expression", "compound_assignment_expr":
				m.markPattern(info.unstable, n.ChildByFieldName("left"))
			case "let_declaration":
				if parent := n.Parent(); parent == nil || !parent.Equal(body) {
					m.markPattern(info.unstable, n.ChildByFieldName("pattern"))
				}
			case "let_condition", "match_arm", "for_expression":
				m.markPattern(info.unstable, n.ChildByFieldName("pattern"))
			case "macro_invocation":
				// A statement macro can declare a local const. An expression
				// nested inside another expression cannot shadow callers.
				parent := n.Parent()
				if parent != nil && parent.Type() == "expression_statement" {
					parent = parent.Parent()
				}
				info.opaqueLimitScope = info.opaqueLimitScope || (parent != nil && parent.Type() == "block")
				return false
			case "function_item", "closure_expression":
				return false
			}
			return true
		})
		functions[name] = info
	}
	reads := map[string]map[int]rustReadOperation{}
	for pass := 0; pass < 16; pass++ {
		changed := false
		for name, fn := range functions {
			if len(fn.params) == 0 {
				continue
			}
			m.walkReadCalls(fn, reads, func(_ *sitter.Node, value rustReadValue, op rustReadOperation) {
				if value.param < 0 {
					return
				}
				if reads[name] == nil {
					reads[name] = map[int]rustReadOperation{}
				}
				if have := reads[name][value.param]; have|op != have {
					reads[name][value.param], changed = have|op, true
				}
			})
		}
		if !changed {
			break
		}
	}
	for _, fn := range functions {
		m.walkReadCalls(fn, reads, func(n *sitter.Node, value rustReadValue, op rustReadOperation) {
			if id := m.impls["Read::"+value.typ]; op&rustReadOperationRead != 0 && value.param < 0 && id != "" {
				emit(n, id, "std_io_read_delegation")
			}
		})
	}
}

func (m rustStdModule) borrowedReader(text string) rustReaderKind {
	text, ok := strings.CutPrefix(text, "&mut ")
	if !ok {
		return 0
	}
	text = strings.TrimSpace(text)
	if strings.HasPrefix(text, "(") && strings.HasSuffix(text, ")") {
		text = strings.TrimSpace(text[1 : len(text)-1])
	}
	text, ok = strings.CutPrefix(text, "impl ")
	if !ok {
		return 0
	}
	var kind rustReaderKind
	for _, bound := range strings.Split(text, "+") {
		switch m.canonical(bound) {
		case "std::io::BufRead":
			kind = rustBufRead
		case "std::io::Read":
			if kind == 0 {
				kind = rustRead
			}
		case "std::io::Write":
		default:
			return 0
		}
	}
	return kind
}

func (m rustStdModule) readerValue(n *sitter.Node, env map[string]rustReadValue, scope *rustReadFunction) rustReadValue {
	shadow := scope.shadow
	if n == nil {
		return rustReadValue{}
	}
	switch n.Type() {
	case "reference_expression":
		return m.readerValue(n.ChildByFieldName("value"), env, scope)
	case "identifier":
		return env[m.text(n)]
	case "struct_expression":
		typ := m.text(n.ChildByFieldName("name"))
		if m.impls["Read::"+typ] != "" && !shadow[typ] {
			return rustReadValue{kind: rustRead, param: -1, typ: typ}
		}
	case "call_expression":
		fn := n.ChildByFieldName("function")
		if fn == nil {
			break
		}
		if fn.Type() == "scoped_identifier" {
			path := m.text(fn)
			root, _, _ := strings.Cut(path, "::")
			args := n.ChildByFieldName("arguments")
			if !shadow[""] && !shadow[root] && m.canonical(path) == "std::io::BufReader::new" && args != nil && args.NamedChildCount() == 1 {
				value := m.readerValue(args.NamedChild(0), env, scope)
				if value.kind != 0 {
					value.kind, value.adapter, value.bufReader = rustBufRead, true, true
					return value
				}
			}
		}
		if fn.Type() == "field_expression" && m.text(fn.ChildByFieldName("field")) == "take" {
			// Read::take preserves the bound of its input; Take<R> also
			// implements BufRead when R does.
			args := n.ChildByFieldName("arguments")
			if args == nil || args.NamedChildCount() != 1 || !m.positiveTakeLimit(args.NamedChild(0), scope) {
				return rustReadValue{}
			}
			value := m.readerValue(fn.ChildByFieldName("value"), env, scope)
			if value.kind != 0 && (value.typ == "" || value.adapter) {
				value.adapter = true
				return value
			}
		}
	}
	return rustReadValue{}
}

// A dynamic limit can be zero. For named limits, accept only an unshadowed
// module-level u64 const with a positive literal or a product of two literals.
func (m rustStdModule) positiveReadLimits(root *sitter.Node) map[string]bool {
	limits := make(map[string]bool)
	for n := range root.NamedChildren() {
		if n.Type() != "const_item" || m.text(n.ChildByFieldName("type")) != "u64" {
			continue
		}
		name := m.text(n.ChildByFieldName("name"))
		if _, imported := m.imports[name]; m.decls[name] != "const_item" || imported {
			continue
		}
		// Rust outer attributes, including cfg, are siblings of the item.
		previous := n.PrevNamedSibling()
		for previous != nil && (previous.Type() == "line_comment" || previous.Type() == "block_comment") {
			previous = previous.PrevNamedSibling()
		}
		if previous != nil && previous.Type() == "attribute_item" {
			continue
		}
		value := rustTakeUnparen(n.ChildByFieldName("value"))
		if m.takeLimitLiteral(value) > 0 {
			limits[name] = true
		} else if value != nil && value.Type() == "binary_expression" && m.text(value.ChildByFieldName("operator")) == "*" {
			left := m.takeLimitLiteral(value.ChildByFieldName("left"))
			right := m.takeLimitLiteral(value.ChildByFieldName("right"))
			if left > 0 && right > 0 && left <= math.MaxUint64/right {
				limits[name] = true
			}
		}
	}
	return limits
}

func (m rustStdModule) positiveTakeLimit(n *sitter.Node, scope *rustReadFunction) bool {
	n = rustTakeUnparen(n)
	if n != nil && n.Type() == "identifier" {
		name := m.text(n)
		return !scope.opaqueLimitScope && !scope.shadow[""] && !scope.shadow[name] && m.readLimits[name]
	}
	return m.takeLimitLiteral(n) > 0
}

func rustTakeUnparen(n *sitter.Node) *sitter.Node {
	for n != nil && n.Type() == "parenthesized_expression" && n.NamedChildCount() == 1 {
		n = n.NamedChild(0)
	}
	return n
}

func (m rustStdModule) takeLimitLiteral(n *sitter.Node) uint64 {
	n = rustTakeUnparen(n)
	if n == nil || n.Type() != "integer_literal" {
		return 0
	}
	text := strings.ReplaceAll(strings.TrimSuffix(m.text(n), "u64"), "_", "")
	base := 10
	if len(text) > 2 && text[0] == '0' {
		switch text[1] {
		case 'x':
			base, text = 16, text[2:]
		case 'o':
			base, text = 8, text[2:]
		case 'b':
			base, text = 2, text[2:]
		}
	}
	value, err := strconv.ParseUint(text, base, 64)
	if err != nil {
		return 0
	}
	return value
}

func (m rustStdModule) walkReadCalls(fn *rustReadFunction, reads map[string]map[int]rustReadOperation, effect func(*sitter.Node, rustReadValue, rustReadOperation)) {
	env := map[string]rustReadValue{}
	for name, value := range fn.params {
		if !fn.unstable[name] {
			env[name] = value
		}
	}
	for stmt := range fn.body.NamedChildren() {
		walkRustNodes(stmt, func(n *sitter.Node) bool {
			switch n.Type() {
			case "function_item", "closure_expression", "macro_invocation", "mod_item":
				return false
			case "call_expression":
				site := n.ChildByFieldName("function")
				if site == nil {
					return true
				}
				if site.Type() == "field_expression" {
					value := m.readerValue(site.ChildByFieldName("value"), env, fn)
					if value.typ != "" && !value.adapter {
						return true
					}
					var op rustReadOperation
					switch m.text(site.ChildByFieldName("field")) {
					case "read":
						op = rustReadOperationRead
					case "read_until", "read_line":
						op = rustReadOperationFill
					}
					if op := value.forwarded(op); op != 0 {
						effect(n, value, op)
					}
				} else if m.localCall(n, fn.shadow) != nil {
					args := n.ChildByFieldName("arguments")
					if args != nil {
						for i := 0; i < int(args.NamedChildCount()); i++ {
							if op := reads[m.text(site)][i]; op != 0 {
								value := m.readerValue(args.NamedChild(i), env, fn)
								if op := value.forwarded(op); op != 0 {
									effect(n, value, op)
								}
							}
						}
					}
				}
			}
			return true
		})
		if stmt.Type() == "let_declaration" {
			pattern := stmt.ChildByFieldName("pattern")
			if pattern == nil || pattern.Type() != "identifier" {
				// A destructuring shadow could replace an existing reader.
				break
			}
			name := m.text(pattern)
			if !fn.unstable[name] {
				env[name] = m.readerValue(stmt.ChildByFieldName("value"), env, fn)
			}
		}
	}
}
