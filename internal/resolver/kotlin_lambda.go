package resolver

import (
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// kotlinReceiver is the receiver of a lambda. typ is nil if it has none, or if
// unknown is set.
type kotlinReceiver struct {
	typ     *graph.Node
	unknown bool
}

// Functions of the standard library that take a lambda without a receiver. The
// lambda of kotlinOnSelf runs on what the function is called on; a bare `apply`
// or `run` runs on a receiver that is in scope already.
var (
	kotlinNoReceiver = []string{
		"all", "also", "any", "associate", "associateBy", "associateWith", "check", "count",
		"distinctBy", "filter", "filterNot", "find", "first", "firstOrNull", "flatMap", "fold",
		"forEach", "forEachIndexed", "getOrElse", "getOrPut", "groupBy", "last", "lastOrNull",
		"lazy", "let", "map", "mapIndexed", "mapNotNull", "maxBy", "maxOf", "minBy", "minOf",
		"none", "onEach", "onFailure", "onSuccess", "partition", "reduce", "repeat", "require",
		"sortedBy", "sortedByDescending", "sumOf", "synchronized", "takeIf", "takeUnless", "use",
	}
	kotlinOnSelf = []string{"apply", "run", "runCatching", "with"}
)

// resolveKotlinLambdaCall binds a bare call in a lambda to the member or the
// extension of a receiver in scope. The innermost receiver that has the name
// decides. decided is false if none has it, or if that isn't known. outside is
// true if all receivers are known and none has the name, so that the call is like
// one outside a lambda.
func (r *Resolver) resolveKotlinLambdaCall(e *graph.Edge, candidates []*graph.Node, stats *ResolveStats) (decided, outside bool) {
	lambdas := graph.KotlinLambdasOf(e)
	if len(lambdas) == 0 || e.Kind != graph.EdgeCalls {
		return false, false
	}
	path, _ := e.Meta["kotlin_import"].(string)
	for _, receiver := range r.kotlinReceivers(e, lambdas) {
		if receiver.unknown {
			return false, false
		}
		if receiver.typ == nil {
			continue
		}
		named, complete := r.kotlinOnReceiver(e, receiver.typ, candidates, path)
		if len(named) == 0 {
			if !complete {
				return false, false
			}
			continue
		}
		only, _ := onlyDeclaration(named, nil)
		if only == nil { // such as an expect function and its actual ones
			return false, false
		}
		e.To = only.ID
		e.Origin = graph.OriginASTResolved
		e.Confidence = 0.9
		e.Meta["resolution"] = "kotlin_lambda_receiver"
		stats.Resolved++
		return true, false
	}
	return false, true
}

// kotlinReceivers returns the receivers of lambdas, in their order. An outer one
// can be what makes the function of an inner one visible.
func (r *Resolver) kotlinReceivers(e *graph.Edge, lambdas []graph.KotlinLambda) []kotlinReceiver {
	receivers := make([]kotlinReceiver, len(lambdas))
	for i, lambda := range slices.Backward(lambdas) {
		receivers[i] = r.kotlinReceiverOf(e, lambda, receivers[i+1:])
	}
	return receivers
}

func (r *Resolver) kotlinReceiverOf(e *graph.Edge, lambda graph.KotlinLambda, outer []kotlinReceiver) kotlinReceiver {
	unknown := kotlinReceiver{unknown: true}
	named := func(name, file string) kotlinReceiver {
		if typ := r.typeNear(e, name, file); typ != nil && typ.Meta["type_flavor"] != "type_alias" {
			return kotlinReceiver{typ: typ}
		}
		return unknown
	}
	if lambda.Receiver != "" {
		return named(lambda.Receiver, e.FilePath)
	}
	if lambda.Callee == "" {
		return unknown
	}
	declared := r.cachedFindNodesByNameInRepoForEdge(lambda.Callee, r.callerRepoPrefix(e), e)
	if !slices.ContainsFunc(declared, func(n *graph.Node) bool { return n.Kind == graph.KindFunction || n.Kind == graph.KindMethod }) {
		switch {
		case lambda.Imports != "":
			return unknown
		case slices.Contains(kotlinNoReceiver, lambda.Callee), lambda.On == "" && slices.Contains(kotlinOnSelf, lambda.Callee):
			return kotlinReceiver{}
		case lambda.On != "" && slices.Contains(kotlinOnSelf, lambda.Callee):
			return named(lambda.On, e.FilePath)
		}
		return unknown
	}
	// An overload or another function of the name that can't take the lambda isn't
	// the one that is called.
	var takes []*graph.Node
	for _, n := range declared {
		if kotlinParamFor(graph.KotlinLambdaParamsOf(n), lambda.Arg) != nil {
			takes = append(takes, n)
		}
	}
	var result *kotlinReceiver
	plain := false
	for _, callee := range r.kotlinLambdaCallees(e, lambda, takes, outer) {
		param := kotlinParamFor(graph.KotlinLambdaParamsOf(callee), lambda.Arg)
		receiver := param.Receiver
		if param.Alias != "" {
			alias := r.typeNear(e, param.Alias, callee.FilePath)
			if alias == nil {
				return unknown
			}
			params := graph.KotlinLambdaParamsOf(alias)
			if len(params) == 0 {
				// A class takes no lambda, and that of an interface has no receiver.
				plain = plain || alias.Kind == graph.KindInterface
				continue
			}
			receiver, callee = params[0].Receiver, alias
		}
		now := kotlinReceiver{}
		if receiver == graph.KotlinUnknownReceiver {
			return unknown
		} else if receiver != "" {
			now = named(receiver, callee.FilePath)
		}
		if result != nil && *result != now {
			return unknown
		}
		result = &now
	}
	if result == nil {
		return kotlinReceiver{unknown: !plain}
	}
	return *result
}

// kotlinParamFor returns the parameter that arg is passed for. Only the last one
// can take a lambda after the call.
func kotlinParamFor(params []graph.KotlinLambdaParam, arg string) *graph.KotlinLambdaParam {
	for i := range params {
		p := &params[i]
		if p.Name == "" {
			break
		}
		if arg == graph.KotlinTrailingLambda && i == len(params)-1 || p.Name == arg || graph.KotlinLambdaPosition(arg) == p.Position {
			return p
		}
	}
	return nil
}

// kotlinLambdaCallees returns the functions that the callee of lambda can be, all
// overloads of one. It is empty if that isn't known.
func (r *Resolver) kotlinLambdaCallees(e *graph.Edge, lambda graph.KotlinLambda, declared []*graph.Node, outer []kotlinReceiver) []*graph.Node {
	if lambda.On != "" {
		typ := r.typeNear(e, lambda.On, e.FilePath)
		if lambda.On == graph.KotlinUnknownReceiver || typ == nil {
			return nil
		}
		named, _ := r.kotlinOnReceiver(e, typ, declared, lambda.Imports)
		return named
	}
	caller := r.cachedGetNode(e.From)
	own := len(outer)
	if caller != nil && nodeReceiverType(caller) != "" {
		outer = append(slices.Clip(outer), kotlinReceiver{typ: r.typeNear(e, nodeReceiverType(caller), caller.FilePath)})
	}
	for i, receiver := range outer {
		if receiver.unknown {
			// As for the call itself, an import decides unless a type has such a member.
			if lambda.Imports == "" || slices.ContainsFunc(declared, kotlinMember) {
				return nil
			}
			break
		}
		if receiver.typ == nil {
			continue
		}
		named, complete := r.kotlinOnReceiver(e, receiver.typ, declared, lambda.Imports)
		// As for any imported call, the class of the caller needs to have the name.
		if len(named) > 0 || !complete && (i < own || lambda.Imports == "") {
			return named
		}
	}
	free := func(visible func(*graph.Node) bool) (named []*graph.Node) {
		for _, n := range declared {
			if !kotlinMember(n) && n.Meta["extension_receiver"] == nil && visible(n) {
				named = append(named, n)
			}
		}
		return named
	}
	if lambda.Imports != "" {
		return free(func(n *graph.Node) bool { return kotlinImportMatches(lambda.Imports, n) })
	}
	return free(func(n *graph.Node) bool { return kotlinSamePackage(caller, n) })
}

// kotlinOnReceiver returns the candidates that a call on typ means: members of it
// or of the nearest parent that has any, or else extensions in scope. complete is
// false if a parent isn't in the repository, which could have the name too.
func (r *Resolver) kotlinOnReceiver(e *graph.Edge, typ *graph.Node, candidates []*graph.Node, path string) (named []*graph.Node, complete bool) {
	caller := r.cachedGetNode(e.From)
	near := func(name string, from *graph.Node) *graph.Node { return r.typeNear(e, name, from.FilePath) }
	types := map[string]bool{}
	complete = kotlinTypeAndParents(r.graph, typ, near, func(t *graph.Node) bool {
		types[t.Name] = true
		for _, c := range candidates {
			if kotlinMember(c) && c.FilePath == t.FilePath && nodeReceiverType(c) == t.Name && c.Meta["companion"] != true &&
				(c.Meta["visibility"] != "private" || c.FilePath == e.FilePath) {
				named = append(named, c)
			}
		}
		return len(named) > 0
	})
	if len(named) > 0 || !complete {
		return named, complete
	}
	for _, c := range candidates {
		if owner, _ := c.Meta["extension_receiver"].(string); owner == "" || !types[owner] {
			continue
		}
		if kotlinImportMatches(path, c) || path == "" && kotlinSamePackage(caller, c) {
			named = append(named, c)
		}
	}
	return named, true
}

// kotlinSamePackage reports whether n is in the package of caller and visible
// there without an import.
func kotlinSamePackage(caller, n *graph.Node) bool {
	return caller != nil && n.Meta["local"] != true && scopePkgOf(n) == scopePkgOf(caller) &&
		(n.Meta["visibility"] != "private" || n.FilePath == caller.FilePath)
}

// kotlinTypeAndParents calls visit with start and then its superclasses and
// interfaces, the nearest first, until it returns true. near returns the type that
// a name means in the file of a node. It reports whether all parents were found.
func kotlinTypeAndParents(g graph.Store, start *graph.Node, near func(name string, from *graph.Node) *graph.Node, visit func(*graph.Node) bool) (complete bool) {
	complete = true
	seen := map[string]bool{start.ID: true}
	for types := []*graph.Node{start}; len(types) > 0; types = types[1:] {
		child := types[0]
		if visit(child) {
			return complete
		}
		var parents []*graph.Node
		if name := scopeMetaString(child.Meta, MetaScopeParentClass); name != "" {
			parents = append(parents, near(javaBaseTypeName(name), child)) // a Java class
		}
		for _, edge := range g.GetOutEdges(child.ID) {
			if edge == nil {
				continue
			}
			switch edge.Kind {
			case graph.EdgeExtends, graph.EdgeImplements, graph.EdgeComposes:
			case graph.EdgeReferences:
				if edge.Meta["ref_context"] != "inherit" { // an interface that extends another
					continue
				}
			default:
				continue
			}
			// The edge may not be resolved yet in this pass.
			if name := graph.UnresolvedName(edge.To); name != "" {
				parents = append(parents, near(name[strings.LastIndexAny(name, ".:")+1:], child))
			} else {
				parents = append(parents, g.GetNode(edge.To))
			}
		}
		for _, parent := range parents {
			if parent == nil {
				complete = false
			} else if !seen[parent.ID] {
				seen[parent.ID] = true
				types = append(types, parent)
			}
		}
	}
	return complete
}
