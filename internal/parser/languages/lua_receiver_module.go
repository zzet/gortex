package languages

import (
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// luaModule is the argument of a require: the module's name and, for a Roblox
// instance path, the whole path (see resolveLuaRequireTarget).
type luaModule struct{ name, path string }

// luaReceiverModules returns the module that the receiver of a call is, by the
// end byte of the called name. The receiver is `require("m")` itself or a local
// that `local x = require("m")` binds, as Lua's scopes have it.
//
// A `require` that a parameter or another local hides loads no known module. A
// local that the file assigns again has none either, and a function that
// the file itself puts into the module (`function x.name()`) isn't the module's.
func luaReceiverModules(root *sitter.Node, src []byte) map[uint32]luaModule {
	w := &luaModuleWalk{src: src, calls: map[uint32]luaModule{}, assigned: map[string]bool{}}
	walkNodes(root, w.noteAssigned)
	w.visit(root, nil)
	return w.calls
}

type luaModuleWalk struct {
	src      []byte
	calls    map[uint32]luaModule
	assigned map[string]bool // `x` and `x.name` that the file assigns after a declaration
}

// luaLocal is one local in scope, innermost first. Its module is empty when it
// is anything else than a required module.
type luaLocal struct {
	name   string
	module luaModule
	loader bool // `local require = require`
	outer  *luaLocal
}

func (w *luaModuleWalk) noteAssigned(n *sitter.Node) {
	switch n.Type() {
	case "assignment_statement":
		if p := n.Parent(); p != nil && p.Type() == "variable_declaration" {
			return
		}
		if targets := firstChildOfType(n, "variable_list"); targets != nil {
			for i, count := 0, int(targets.NamedChildCount()); i < count; i++ {
				w.assigned[targets.NamedChild(i).Content(w.src)] = true
			}
		}
	case "function_declaration":
		if name := n.ChildByFieldName("name"); name != nil && !isLuaLocalFunction(n) {
			w.assigned[luaCalleeKey(name, w.src)] = true
		}
	}
}

func (w *luaModuleWalk) visit(n *sitter.Node, scope *luaLocal) {
	w.visitBlock(n, scope)
}

// visitBlock walks the children of n, each in the scope that those before it
// leave, and returns the scope at its end.
func (w *luaModuleWalk) visitBlock(n *sitter.Node, scope *luaLocal) *luaLocal {
	for i, count := 0, int(n.NamedChildCount()); i < count; i++ {
		scope = w.visitStatement(n.NamedChild(i), scope)
	}
	return scope
}

// visitStatement walks n and returns the scope that follows it.
func (w *luaModuleWalk) visitStatement(n *sitter.Node, scope *luaLocal) *luaLocal {
	switch n.Type() {
	case "variable_declaration":
		w.visit(n, scope) // the values don't see the new locals yet
		return w.declare(n, scope)
	case "function_declaration", "function_definition":
		inner := scope
		if name := n.ChildByFieldName("name"); name != nil && isLuaLocalFunction(n) {
			scope = &luaLocal{name: name.Content(w.src), outer: scope}
			inner = scope
		}
		if params := n.ChildByFieldName("parameters"); params != nil {
			inner = w.shadow(params, inner)
		}
		w.visit(n, inner)
	case "for_statement":
		inner := scope
		if clause := n.ChildByFieldName("clause"); clause != nil {
			w.visit(clause, scope)
			names := clause
			if list := firstChildOfType(clause, "variable_list"); list != nil {
				names = list
			}
			inner = w.shadow(names, scope)
		}
		if body := n.ChildByFieldName("body"); body != nil {
			w.visit(body, inner)
		}
	case "repeat_statement":
		// The condition sees the locals of the body.
		inner := scope
		if body := n.ChildByFieldName("body"); body != nil {
			inner = w.visitBlock(body, scope)
		}
		if condition := n.ChildByFieldName("condition"); condition != nil {
			w.visitStatement(condition, inner)
		}
	case "function_call":
		w.noteCall(n, scope)
		w.visit(n, scope)
	default:
		w.visit(n, scope)
	}
	return scope
}

// declare adds the locals of a `local a, b = …` statement.
func (w *luaModuleWalk) declare(n *sitter.Node, scope *luaLocal) *luaLocal {
	names, values := n, (*sitter.Node)(nil)
	if assign := firstChildOfType(n, "assignment_statement"); assign != nil {
		names, values = assign, firstChildOfType(assign, "expression_list")
	}
	names = firstChildOfType(names, "variable_list")
	if names == nil {
		return scope
	}
	value, before := 0, scope
	for i, count := 0, int(names.NamedChildCount()); i < count; i++ {
		name := names.NamedChild(i)
		if name.Type() != "identifier" {
			continue // `<const>` or a type
		}
		local := &luaLocal{name: name.Content(w.src), outer: scope}
		if values != nil && value < int(values.NamedChildCount()) {
			initial := values.NamedChild(value)
			local.module = w.requiredModule(initial, before)
			local.loader = initial.Type() == "identifier" && initial.Content(w.src) == "require" && w.isLoader(before)
		}
		value++
		scope = local
	}
	return scope
}

// shadow adds the names of a parameter list or a for clause.
func (w *luaModuleWalk) shadow(names *sitter.Node, scope *luaLocal) *luaLocal {
	for i, count := 0, int(names.NamedChildCount()); i < count; i++ {
		name := names.NamedChild(i)
		if name.Type() == "parameter" { // Luau
			name = name.NamedChild(0)
		}
		if name != nil && name.Type() == "identifier" {
			scope = &luaLocal{name: name.Content(w.src), outer: scope}
		}
	}
	return scope
}

func (w *luaModuleWalk) noteCall(n *sitter.Node, scope *luaLocal) {
	callee := n.ChildByFieldName("name")
	if callee == nil {
		return
	}
	table := callee.ChildByFieldName("table")
	if table == nil {
		return
	}
	module := w.requiredModule(table, scope)
	if table.Type() == "identifier" {
		name := table.Content(w.src)
		if w.assigned[name] || w.assigned[luaCalleeKey(callee, w.src)] {
			return
		}
		for local := scope; local != nil; local = local.outer {
			if local.name == name {
				module = local.module
				break
			}
		}
	}
	if module.name != "" {
		w.calls[callee.EndByte()] = module
	}
}

// isLoader reports whether `require` is Lua's own in this scope.
func (w *luaModuleWalk) isLoader(scope *luaLocal) bool {
	for ; scope != nil; scope = scope.outer {
		if scope.name == "require" {
			return scope.loader && !w.assigned["require"]
		}
	}
	return !w.assigned["require"]
}

// requiredModule returns the module of a `require("m")` call. A require of a
// variable names none.
func (w *luaModuleWalk) requiredModule(n *sitter.Node, scope *luaLocal) luaModule {
	if n == nil || n.Type() != "function_call" {
		return luaModule{}
	}
	callee, args := n.ChildByFieldName("name"), n.ChildByFieldName("arguments")
	if callee == nil || args == nil || callee.Type() != "identifier" || callee.Content(w.src) != "require" || !w.isLoader(scope) {
		return luaModule{}
	}
	arg := args.NamedChild(0)
	if arg == nil || arg.Type() == "identifier" {
		return luaModule{}
	}
	name, path := resolveLuaRequireTarget(arg, w.src)
	return luaModule{name, path}
}

// isLuaLocalFunction tells `local function f()` from `function f()`.
func isLuaLocalFunction(n *sitter.Node) bool {
	first := n.Child(0)
	return first != nil && first.Type() == "local"
}

// luaCalleeKey spells `x:name` as `x.name`.
func luaCalleeKey(n *sitter.Node, src []byte) string {
	table, method := n.ChildByFieldName("table"), n.ChildByFieldName("method")
	if table == nil || method == nil {
		return n.Content(src)
	}
	return table.Content(src) + "." + method.Content(src)
}

// addLuaMethodCall adds a call through a receiver. The calls of one caller with
// the same name share an edge when they are on one line, so the edge has a module
// only if they agree on it.
func addLuaMethodCall(result *parser.ExtractionResult, edge *graph.Edge, module luaModule) {
	for i := len(result.Edges) - 1; i >= 0 && result.Edges[i].Kind == graph.EdgeCalls && result.Edges[i].Line == edge.Line; i-- {
		if same := result.Edges[i]; same.From == edge.From && same.To == edge.To {
			if name, _ := same.Meta[graph.LuaModuleMeta].(string); name != module.name {
				same.Meta = nil
			}
			return
		}
	}
	if module.name != "" {
		edge.Meta = map[string]any{graph.LuaModuleMeta: module.name}
		if module.path != "" {
			edge.Meta["roblox_path"] = module.path
		}
	}
	result.Edges = append(result.Edges, edge)
}
