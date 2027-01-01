package languages

import (
	"strconv"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// A lambda runs on a receiver when the parameter it is passed for says so, as
// `block: Module.() -> Unit` does. That parameter is usually declared in another
// file, so the extractor only writes down which lambdas a call is in
// (graph.MetaKotlinLambdas), and what the parameters of a function expect of a
// lambda (graph.MetaKotlinLambdaParams). The resolver puts the two together.

// kotlinLambdaUse is the call that a lambda is passed to, and as which argument.
type kotlinLambdaUse struct {
	callee string // "" if it isn't a plain name
	on     string // what callee is called on, as written
	arg    string // as in graph.KotlinLambda
	scope  *kotlinScope
	at     uint32
	line   int
}

// kotlinLambdaUses adds the lambdas that a call in scope is given directly, by
// node id.
func kotlinLambdaUses(call *sitter.Node, src []byte, scope *kotlinScope, uses map[uintptr]kotlinLambdaUse) {
	suffix := firstChildOfType(call, "call_suffix")
	if suffix == nil {
		return
	}
	use := kotlinLambdaUse{scope: scope, at: call.StartByte(), line: int(call.StartPoint().Row) + 1}
	switch callee := call.NamedChild(0); callee.Type() {
	case "simple_identifier":
		use.callee = callee.Content(src)
		if use.callee == "with" {
			use.on = kotlinFirstArgument(call, src)
		}
	case "navigation_expression":
		if suffix := firstChildOfType(callee, "navigation_suffix"); suffix != nil {
			if name := firstChildOfType(suffix, "simple_identifier"); name != nil {
				use.callee = name.Content(src)
				use.on = callee.NamedChild(0).Content(src)
			}
		}
	}
	for c := range suffix.NamedChildren() {
		switch c.Type() {
		case "annotated_lambda":
			if lambda := firstChildOfType(c, "lambda_literal"); lambda != nil {
				use.arg = graph.KotlinTrailingLambda
				uses[lambda.Id()] = use
			}
		case "value_arguments":
			position := 0
			for arg := range c.NamedChildren() {
				if arg.Type() != "value_argument" {
					continue
				}
				if lambda := firstChildOfType(arg, "lambda_literal"); lambda != nil {
					use.arg = strconv.Itoa(position)
					if name := firstChildOfType(arg, "simple_identifier"); name != nil {
						use.arg = name.Content(src)
					}
					uses[lambda.Id()] = use
				}
				position++
			}
		}
	}
}

// lambdasAround returns the lambdas around a call in this scope, the innermost
// first. An extension function around them counts as the last one, since its
// receiver is in scope too. It is nil for a call in no lambda.
func (s *kotlinScope) lambdasAround(describe func(kotlinLambdaUse) graph.KotlinLambda) []graph.KotlinLambda {
	if s == nil || !s.inLambda {
		return nil
	}
	var around []graph.KotlinLambda
	for ; s != nil; s = s.parent {
		switch {
		case s.lambda == nil:
		case s.lambda.callee == "":
			return append(around, graph.KotlinLambda{})
		default:
			around = append(around, describe(*s.lambda))
		}
		if s.function {
			if s.extends != "" {
				around = append(around, graph.KotlinLambda{Receiver: s.extends})
			}
			break
		}
		if s.members {
			break
		}
	}
	return around
}

// describeKotlinLambda says what decides the receiver of a lambda. typeOn returns
// the type of what the function is called on.
func describeKotlinLambda(use kotlinLambdaUse, imports map[string][]string, typeOn func(kotlinLambdaUse) string) graph.KotlinLambda {
	if use.on == "" {
		if _, variable := use.scope.lookup(use.callee, use.at); variable {
			return graph.KotlinLambda{}
		}
	}
	paths := imports[use.callee]
	lambda := graph.KotlinLambda{Callee: use.callee, Arg: use.arg, Imports: strings.Join(paths, ",")}
	if len(paths) == 1 { // `import a.b.go as run` declares it as go
		lambda.Callee = paths[0][strings.LastIndexByte(paths[0], '.')+1:]
	}
	if use.on != "" {
		lambda.On = typeOn(use)
	}
	return lambda
}

// kotlinFirstArgument returns the first argument of call as written.
func kotlinFirstArgument(call *sitter.Node, src []byte) string {
	suffix := firstChildOfType(call, "call_suffix")
	if suffix == nil {
		return ""
	}
	args := firstChildOfType(suffix, "value_arguments")
	if args == nil || args.NamedChildCount() == 0 {
		return ""
	}
	return args.NamedChild(0).Content(src)
}

// stampKotlinLambdaParams records on a function what its parameters expect of a
// lambda.
func stampKotlinLambdaParams(ownerID string, fn *sitter.Node, src []byte, result *parser.ExtractionResult) {
	params := kotlinParamsList(fn)
	if params == nil {
		return
	}
	typeParams := kotlinTypeParams(fn, src)
	var lambdas []graph.KotlinLambdaParam
	position, last := 0, false
	for p := range params.NamedChildren() {
		if p.Type() != "parameter" {
			continue
		}
		last = false
		if name := firstChildOfType(p, "simple_identifier"); name != nil {
			if l, ok := kotlinLambdaType(p, typeParams, src); ok {
				l.Name, l.Position, last = name.Content(src), position, true
				lambdas = append(lambdas, l)
			}
		}
		position++
	}
	if len(lambdas) == 0 {
		return
	}
	if !last {
		lambdas = append(lambdas, graph.KotlinLambdaParam{Position: position - 1})
	}
	for i := len(result.Nodes) - 1; i >= 0; i-- {
		if n := result.Nodes[i]; n.ID == ownerID {
			if n.Meta == nil {
				n.Meta = map[string]any{}
			}
			n.Meta[graph.MetaKotlinLambdaParams] = graph.EncodeKotlinLambdaParams(lambdas)
			return
		}
	}
}

// kotlinLambdaType reads the declared type in decl as that of a lambda. A plain
// type name can be an alias of one.
func kotlinLambdaType(decl *sitter.Node, typeParams map[string]bool, src []byte) (graph.KotlinLambdaParam, bool) {
	for decl != nil {
		if fn := firstChildOfType(decl, "function_type"); fn != nil {
			receiver := firstChildOfType(fn, "receiver_type")
			if receiver == nil {
				return graph.KotlinLambdaParam{}, true
			}
			outer, name := kotlinBareTypeName(receiver, src)
			if name == "" || typeParams[name] || isKotlinTypeName(outer) {
				return graph.KotlinLambdaParam{Receiver: graph.KotlinUnknownReceiver}, true
			}
			return graph.KotlinLambdaParam{Receiver: name}, true
		}
		if outer, name := kotlinBareTypeName(decl, src); name != "" {
			if normalizeKotlinTypeName(name) == "" || typeParams[name] || isKotlinTypeName(outer) {
				return graph.KotlinLambdaParam{}, false
			}
			return graph.KotlinLambdaParam{Alias: name}, true
		}
		inner := firstChildOfType(decl, "nullable_type")
		if inner == nil {
			inner = firstChildOfType(decl, "parenthesized_type")
		}
		decl = inner
	}
	return graph.KotlinLambdaParam{}, false
}

// emitKotlinFunctionAliases adds a node for each `typealias` of a function type,
// with the receiver of that type.
func emitKotlinFunctionAliases(root *sitter.Node, src []byte, filePath, fileID string, result *parser.ExtractionResult, seen map[string]bool) {
	for c := range root.NamedChildren() {
		if c.Type() != "type_alias" {
			continue
		}
		name := firstChildOfType(c, "type_identifier")
		lambda, ok := kotlinLambdaType(c, kotlinTypeParams(c, src), src)
		if name == nil || !ok || lambda.Alias != "" {
			continue
		}
		id := filePath + "::" + name.Content(src)
		if seen[id] {
			continue
		}
		seen[id] = true
		line := int(c.StartPoint().Row) + 1
		result.Nodes = append(result.Nodes, &graph.Node{
			ID: id, Kind: graph.KindType, Name: name.Content(src),
			FilePath: filePath, StartLine: line, EndLine: int(c.EndPoint().Row) + 1,
			Language: "kotlin",
			Meta: map[string]any{
				"type_flavor":                "type_alias",
				graph.MetaKotlinLambdaParams: graph.EncodeKotlinLambdaParams([]graph.KotlinLambdaParam{lambda}),
			},
		})
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileID, To: id, Kind: graph.EdgeDefines, FilePath: filePath, Line: line,
		})
	}
}
