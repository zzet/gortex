package languages

import (
	"slices"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func TestKotlinLambdaParams(t *testing.T) {
	nodes, _ := runKotlinExtract(t, "x/Module.kt", `package x

typealias ModuleDeclaration = Module.() -> Unit
typealias Action = (Int) -> Unit
typealias Modules = List<Module>

fun module(eager: Boolean = false, block: ModuleDeclaration): Module = Module()
fun build(block: (Module.() -> Unit)?, tag: Int) {}
fun each(action: (Module) -> Unit) {}
fun <T> configure(on: T, block: T.() -> Unit) {}
fun plain(count: Int) {}
`)
	want := map[string][]graph.KotlinLambdaParam{
		"ModuleDeclaration": {{Receiver: "Module"}},
		"Action":            {{}},
		"module":            {{Name: "block", Position: 1, Alias: "ModuleDeclaration"}},
		"build":             {{Name: "block", Receiver: "Module"}, {Position: 1}},
		"each":              {{Name: "action"}},
		"configure":         {{Name: "block", Position: 1, Receiver: graph.KotlinUnknownReceiver}},
		"plain":             nil,
	}
	got := map[string][]graph.KotlinLambdaParam{}
	for _, n := range nodes {
		if n.Kind == graph.KindFunction || n.Kind == graph.KindType {
			got[n.Name] = graph.KotlinLambdaParamsOf(n)
		}
	}
	if len(got) != len(want) {
		t.Errorf("functions and aliases = %v", got)
	}
	for name, params := range want {
		if !slices.Equal(got[name], params) {
			t.Errorf("%s takes %+v, want %+v", name, got[name], params)
		}
	}
}

func TestKotlinCallNamesItsLambdas(t *testing.T) {
	_, edges := runKotlinExtract(t, "x/App.kt", `package x

import org.koin.dsl.module as define

fun app(registry: Registry) {
    outside()
    define { trailing() }
    register(1, { positional() })
    register(block = { named() })
    registry.register { register { nested() } }
}

fun Module.extend() {
    each { extended() }
}
`)
	want := map[string][]graph.KotlinLambda{
		"outside":    nil,
		"trailing":   {{Callee: "module", Arg: "*", Imports: "org.koin.dsl.module"}},
		"positional": {{Callee: "register", Arg: "1"}},
		"named":      {{Callee: "register", Arg: "block"}},
		"nested":     {{Callee: "register", Arg: "*"}, {Callee: "register", Arg: "*", On: "Registry"}},
		"extended":   {{Callee: "each", Arg: "*"}, {Receiver: "Module"}},
	}
	for name, lambdas := range want {
		i := slices.IndexFunc(edges, func(e *graph.Edge) bool {
			return e.Kind == graph.EdgeCalls && strings.TrimPrefix(graph.UnresolvedName(e.To), "*.") == name
		})
		if i < 0 {
			t.Errorf("no call of %s", name)
		} else if got := graph.KotlinLambdasOf(edges[i]); !slices.Equal(got, lambdas) {
			t.Errorf("%s is in %+v, want %+v", name, got, lambdas)
		}
	}
}
