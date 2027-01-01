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
	caller := r.cachedGetNode(e.From)
	named := func(name string, from *graph.Node) kotlinReceiver {
		if typ := r.kotlinType(e, name, from); typ != nil && typ.Meta["type_flavor"] != "type_alias" {
			return kotlinReceiver{typ: typ}
		}
		return unknown
	}
	if lambda.Receiver != "" {
		return named(lambda.Receiver, caller)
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
			return named(lambda.On, caller)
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
			alias := r.kotlinType(e, param.Alias, callee)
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
			now = named(receiver, callee)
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
	caller := r.cachedGetNode(e.From)
	if lambda.On != "" {
		typ := r.kotlinType(e, lambda.On, caller)
		if lambda.On == graph.KotlinUnknownReceiver || typ == nil {
			return nil
		}
		named, _ := r.kotlinOnReceiver(e, typ, declared, lambda.Imports)
		return named
	}
	own := len(outer)
	if caller != nil && nodeReceiverType(caller) != "" {
		outer = append(slices.Clip(outer), kotlinReceiver{typ: r.kotlinType(e, kotlinOwner(caller), caller)})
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
	near := func(name string, from *graph.Node) *graph.Node { return r.kotlinType(e, name, from) }
	types := map[string]bool{}
	complete = kotlinTypeAndParents(r.graph, typ, near, func(t *graph.Node) bool {
		types[t.ID] = true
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
		if c.Meta["extension_receiver"] == nil || !kotlinImportMatches(path, c) && (path != "" || !kotlinSamePackage(caller, c)) {
			continue
		}
		if owner := r.kotlinType(e, kotlinOwner(c), c); owner != nil && types[owner.ID] {
			named = append(named, c)
		} else if owner == nil && nodeReceiverType(c) == typ.Name {
			complete = false // one for this type or another of the same name
		}
	}
	return named, complete
}

// kotlinOwner returns the type that a function is a member of or an extension for, as
// kotlinType takes it.
func kotlinOwner(fn *graph.Node) string {
	if path, _ := fn.Meta[graph.MetaKotlinExtensionType].(string); path != "" {
		return path
	}
	return nodeReceiverType(fn)
}

// kotlinType returns the type that name means in the file of from. name has the package
// in front if the file imports the type. Otherwise one in the package of the file goes
// first. Another one comes from a star import, so it counts only if no other package
// has the name.
func (r *Resolver) kotlinType(e *graph.Edge, name string, from *graph.Node) *graph.Node {
	if from == nil {
		return nil
	}
	dot := strings.LastIndexByte(name, '.')
	var types, own []*graph.Node
	packages := map[string]bool{}
	for _, n := range r.cachedFindNodesByNameInRepoForEdge(name[dot+1:], r.callerRepoPrefix(e), e) {
		if n.Kind != graph.KindType && n.Kind != graph.KindInterface {
			continue
		}
		pkg := scopePkgOf(n)
		if dot >= 0 && pkg != name[:dot] {
			continue
		}
		types = append(types, n)
		packages[pkg] = true
		if pkg == scopePkgOf(from) {
			own = append(own, n)
		}
	}
	if dot < 0 && len(own) > 0 {
		types = own
	} else if len(packages) > 1 {
		return nil
	}
	return nearestType(types, from.FilePath, r.dirFor)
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
