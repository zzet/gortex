//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

// Like Koin: functions take a lambda through a type alias, and the members of its
// receiver take further ones.
var kotlinLambdaFiles = map[string]string{
	"core/Module.kt": `package lib.core

interface Registry { fun size(): Int }

class Module : Registry {
    fun single(name: String = "", definition: Definition) {}
    fun single(registry: Registry) {}
    fun scope(body: ScopeDsl.() -> Unit) {}
    override fun size() = 0
}

class ScopeDsl { fun scoped(definition: Definition) {} }

class Scope { fun get(): Any = 1 }

fun Module.factory(definition: Scope.() -> Any) {}
`,
	"core/Aliases.kt": "package lib.core\n\ntypealias Definition = Scope.() -> Any\n\ntypealias Declaration = Module.() -> Unit\n",
	"dsl/Dsl.kt": `package lib.dsl

import lib.core.Declaration
import lib.core.Module
import lib.core.Scope

fun module(early: Boolean = false, declaration: Declaration) {}

fun plain(body: () -> Unit) {}

fun <T> build(body: T.() -> Unit) {}

fun both(first: Scope.() -> Unit, second: Module.() -> Unit) {}

fun overloaded(body: Scope.() -> Unit) {}

fun overloaded(name: String, body: Module.() -> Unit) {}

fun get() {}
`,
	"other/Other.kt": `package other

class Cache { fun single(definition: () -> Any) {}; fun get(): Any = 1; fun size() = 2 }

class Names { fun names() {} }
`,
}

func kotlinLambdaIndex(t *testing.T, root string) (*graph.Graph, *Indexer) {
	t.Helper()
	g := graph.New()
	cfg := config.Default().Index
	cfg.Workers = 1
	reg := builderRegistry()
	reg.Register(languages.NewKotlinExtractor())
	idx := New(g, reg, cfg, zap.NewNop())
	idx.SetRepoPrefix(builderRepoPrefix)
	_, err := idx.Index(root)
	require.NoError(t, err)
	return g, idx
}

// kotlinTargetsOf returns where the calls of name in main go, "" for an open one.
func kotlinTargetsOf(g *graph.Graph, name string) (targets []string) {
	for _, e := range g.GetOutEdges(builderRepoPrefix + "/app/Main.kt::main") {
		if e.Kind != graph.EdgeCalls {
			continue
		}
		if graph.IsUnresolvedTarget(e.To) {
			if strings.HasSuffix(e.To, "."+name) {
				targets = append(targets, "")
			}
		} else if n := g.GetNode(e.To); n != nil && n.Name == name {
			targets = append(targets, strings.TrimPrefix(e.To, builderRepoPrefix+"/"))
		}
	}
	return targets
}

func TestKotlinLambdaReceiverDecidesCalls(t *testing.T) {
	const (
		single  = "core/Module.kt::Module.single"
		scoped  = "core/Module.kt::ScopeDsl.scoped"
		get     = "core/Module.kt::Scope.get"
		dslGet  = "dsl/Dsl.kt::get"
		factory = "core/Module.kt::Module.factory"
	)
	for name, tc := range map[string]struct {
		imports, body, call string
		want                []string
	}{
		"alias":                        {"lib.dsl.module", "module { single { 1 } }", "single", []string{single}},
		"argument in front":            {"lib.dsl.module", "module(true) { single { 1 } }", "single", []string{single}},
		"named argument":               {"lib.dsl.module", "module(declaration = { single { 1 } })", "single", []string{single}},
		"position":                     {"lib.dsl.both", "both({ get() }, { single { 1 } })", "get", []string{get}},
		"after the call":               {"lib.dsl.both", "both({ get() }) { single { 1 } }", "single", []string{single}},
		"renamed import":               {"lib.dsl.module as m", "m { single { 1 } }", "single", []string{single}},
		"lambda in a lambda":           {"lib.dsl.module", "module { single { get() } }", "get", []string{get}},
		"member's own lambda":          {"lib.dsl.module", "module { scope { scoped { get() } } }", "scoped", []string{scoped}},
		"outer receiver":               {"lib.dsl.module", "module { scope { single { 1 } } }", "single", []string{single}},
		"standard function between":    {"lib.dsl.module", "module { list.forEach { single { 1 } } }", "single", []string{single}},
		"function without receiver":    {"lib.dsl.module,lib.dsl.plain", "module { plain { single { 1 } } }", "single", []string{single}},
		"extension":                    {"lib.dsl.module,lib.core.factory", "module { factory { 1 } }", "factory", []string{factory}},
		"extension takes a lambda":     {"lib.dsl.module,lib.core.factory", "module { factory { get() } }", "get", []string{get}},
		"apply":                        {"lib.core.Module", "Module().apply { single { 1 } }", "single", []string{single}},
		"with":                         {"lib.core.Module", "val m: Module = make()\n    with(m) { single { 1 } }", "single", []string{single}},
		"overloads":                    {"lib.dsl.overloaded", "overloaded(\"a\") { single { 1 } }", "single", []string{""}},
		"member before the import":     {"lib.dsl.module,lib.dsl.get", "module { single { get() } }", "get", []string{get}},
		"import, no receiver has it":   {"lib.dsl.module,lib.dsl.get", "module { get() }", "get", []string{dslGet}},
		"unknown receiver":             {"lib.dsl.build", "build<Any> { single { 1 } }", "single", []string{""}},
		"unknown receiver, and import": {"lib.dsl.build,lib.dsl.get", "build<Any> { get() }", "get", []string{""}},
		"function from outside":        {"ext.install", "install { single { 1 } }", "single", []string{""}},
		"unknown one around":           {"lib.dsl.module,ext.install", "install { module { single { 1 } } }", "single", []string{single}},
		"unknown one in between":       {"lib.dsl.module,ext.install", "module { install { single { 1 } } }", "single", []string{""}},
		"lambda in a variable":         {"lib.dsl.module", "module { val f: Any = { single { 1 } } }", "single", []string{""}},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			builderWriteTree(t, root, kotlinLambdaFiles)
			imports := "import " + strings.ReplaceAll(tc.imports, ",", "\nimport ")
			writeFileMk(t, filepath.Join(root, "app", "Main.kt"), "package app\n\n"+imports+"\n\nfun main(list: List<Int>) {\n    "+tc.body+"\n}\n")
			g, _ := kotlinLambdaIndex(t, root)
			require.Equal(t, tc.want, kotlinTargetsOf(g, tc.call))
		})
	}
}

// The calls in a lambda follow when another file changes what gives them their
// receiver, as in a new index.
func TestKotlinLambdaCallsFollowSave(t *testing.T) {
	const main = "package app\n\nimport lib.dsl.module\nimport lib.core.factory\n\nfun main() {\n    module {\n        single { get() }\n        factory { get() }\n    }\n}\n"
	const single, other = "core/Module.kt::Module.single", "other/Other.kt::Cache.single"
	for name, tc := range map[string]struct {
		file, old, new string
		before, after  string
	}{
		"receiver of the function":        {"dsl/Dsl.kt", "declaration: Declaration", "declaration: other.Cache.() -> Unit", single, other},
		"receiver becomes unknown":        {"dsl/Dsl.kt", "module(early: Boolean = false, declaration: Declaration)", "<T> module(early: Boolean = false, declaration: T.() -> Unit)", single, ""},
		"alias":                           {"core/Aliases.kt", "Declaration = Module", "Declaration = Cache", single, other},
		"alias removed":                   {"core/Aliases.kt", "typealias Declaration = Module.() -> Unit\n", "", single, ""},
		"function removed":                {"dsl/Dsl.kt", "fun module(early: Boolean = false, declaration: Declaration) {}\n", "", single, ""},
		"another overload":                {"dsl/Dsl.kt", "fun get() {}", "fun module(declaration: Scope.() -> Unit) {}", single, ""},
		"member removed":                  {"core/Module.kt", "single(", "factory(", single, other},
		"only a comment":                  {"dsl/Dsl.kt", "fun get() {}", "fun get() { /* later */ }", single, single},
		"lambda of the member, an alias":  {"core/Aliases.kt", "Definition = Scope", "Definition = Cache", single, single},
		"lambda of the member, in itself": {"core/Module.kt", "definition: Definition) {}\n    fun single(r", "definition: Cache.() -> Any) {}\n    fun single(r", single, single},
	} {
		for _, single := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, single=%t", name, single), func(t *testing.T) {
				root := t.TempDir()
				builderWriteTree(t, root, kotlinLambdaFiles)
				writeFileMk(t, filepath.Join(root, "app", "Main.kt"), main)
				file := filepath.Join(root, filepath.FromSlash(tc.file))
				text := kotlinLambdaFiles[tc.file]
				save := func(g *graph.Graph, idx *Indexer, text string) {
					bumpMtime(t, file, text)
					if single {
						require.NoError(t, idx.IndexFile(file))
					} else {
						_, err := idx.IncrementalReindexPaths(root, []string{file})
						require.NoError(t, err)
					}
					fresh, _ := kotlinLambdaIndex(t, root)
					require.Equal(t, callRows(fresh), callRows(g))
				}
				g, idx := kotlinLambdaIndex(t, root)
				require.Equal(t, []string{tc.before}, kotlinTargetsOf(g, "single"))
				changed := strings.ReplaceAll(text, tc.old, tc.new)
				require.NotEqual(t, text, changed)
				save(g, idx, changed)
				require.Equal(t, []string{tc.after}, kotlinTargetsOf(g, "single"))
				save(g, idx, text)
				require.Equal(t, []string{tc.before}, kotlinTargetsOf(g, "single"))
			})
		}
	}
}

func TestKotlinLambdaCallsInTheSavedFile(t *testing.T) {
	const text = "package app\n\nimport lib.core.Module\nimport other.Cache\n\nfun build(body: Module.() -> Unit) {}\n\nfun main() {\n    build { single { get() } }\n}\n"
	root := t.TempDir()
	builderWriteTree(t, root, kotlinLambdaFiles)
	file := filepath.Join(root, "app", "Main.kt")
	writeFileMk(t, file, strings.Replace(text, "Module.()", "Unknown.()", 1))
	g, idx := kotlinLambdaIndex(t, root)
	require.Equal(t, []string{""}, kotlinTargetsOf(g, "single"))
	for _, tc := range []struct{ receiver, want string }{
		{"Module", "core/Module.kt::Module.single"}, {"Cache", "other/Other.kt::Cache.single"}, {"Unknown", ""},
	} {
		bumpMtime(t, file, strings.Replace(text, "Module.()", tc.receiver+".()", 1))
		_, err := idx.IncrementalReindexPaths(root, []string{file})
		require.NoError(t, err)
		require.Equal(t, []string{tc.want}, kotlinTargetsOf(g, "single"))
		fresh, _ := kotlinLambdaIndex(t, root)
		require.Equal(t, callRows(fresh), callRows(g))
	}
}

// A receiver goes with the file that gives it, and comes back with that file.
func TestKotlinLambdaCallsFollowDeletion(t *testing.T) {
	const main = "package app\n\nimport lib.dsl.module\nimport lib.core.Module\nimport lib.core.factory\n\nfun main() {\n    module {\n        single { get() }\n        factory { get() }\n        size()\n    }\n    Module().apply { size() }\n}\n"
	files := maps.Clone(kotlinLambdaFiles)
	files["app/Main.kt"] = main
	files["core/Registry.kt"] = "package lib.core\n\ninterface Registry { fun size(): Int = 0 }\n"
	files["core/Module.kt"] = strings.NewReplacer("interface Registry { fun size(): Int }\n\n", "", "    override fun size() = 0\n", "").Replace(files["core/Module.kt"])
	linked := map[string][]string{
		"single": {"core/Module.kt::Module.single"}, "size": {"core/Registry.kt::Registry.size", "core/Registry.kt::Registry.size"},
		"get": {"core/Module.kt::Scope.get", "core/Module.kt::Scope.get"},
	}
	for file, away := range map[string]map[string][]string{
		"dsl/Dsl.kt":       {"single": {""}, "size": {"", "core/Registry.kt::Registry.size"}, "get": {"", ""}},
		"core/Aliases.kt":  {"single": {""}, "size": {"", "core/Registry.kt::Registry.size"}},
		"core/Module.kt":   {"single": {"other/Other.kt::Cache.single"}, "size": {"", ""}},
		"core/Registry.kt": {"single": {"core/Module.kt::Module.single"}},
		"other/Other.kt":   linked,
	} {
		for how, remove := range map[string]func(*Indexer, string, string) error{
			"save": func(idx *Indexer, root, file string) error {
				_, err := idx.IncrementalReindexPaths(root, []string{file})
				return err
			},
			"evict": func(idx *Indexer, _, file string) error { idx.EvictFile(file); return nil },
			"whole": func(idx *Indexer, root, _ string) error { _, err := idx.IncrementalReindexPaths(root, nil); return err },
		} {
			t.Run(file+"/"+how, func(t *testing.T) {
				root := t.TempDir()
				builderWriteTree(t, root, files)
				g, idx := kotlinLambdaIndex(t, root)
				check := func(want map[string][]string) {
					t.Helper()
					fresh, _ := kotlinLambdaIndex(t, root)
					require.Equal(t, callRows(fresh), callRows(g))
					for name, targets := range want {
						require.ElementsMatch(t, targets, kotlinTargetsOf(g, name), name)
					}
				}
				check(linked)
				path := filepath.Join(root, filepath.FromSlash(file))
				require.NoError(t, os.Remove(path))
				require.NoError(t, remove(idx, root, path))
				check(away)
				writeFileMk(t, path, files[file])
				_, err := idx.IncrementalReindexPaths(root, []string{path})
				require.NoError(t, err)
				check(linked)
			})
		}
	}
}

// Two packages with a type of the same name, as in Arrow.
func TestKotlinLambdaReceiverPackage(t *testing.T) {
	files := map[string]string{
		"p/Effect.kt": "package p\n\nclass Effect\n\nfun Effect.bind() = \"p\"\n\nfun pScope(block: Effect.() -> String) {}\n",
		"q/Effect.kt": "package q\n\nclass Effect\n\nfun qScope(block: Effect.() -> String) {}\n",
		// Extensions and functions for the types of other packages.
		"r/Imported.kt": "package r\n\nimport p.Effect\n\nfun Effect.raise() {}\n\nfun imported(block: Effect.() -> Unit) {}\n\nfun written(block: q.Effect.() -> Unit) {}\n",
		"s/Renamed.kt":  "package s\n\nimport q.Effect as E\n\nfun E.raise() {}\n\nfun renamed(block: E.() -> Unit) {}\n",
		"u/Star.kt":     "package u\n\nimport p.*\n\nfun star(block: Effect.() -> Unit) {}\n",
	}
	const outer, bind = "app/Main.kt::Outer.bind", "p/Effect.kt::Effect.bind"
	for name, tc := range map[string]struct {
		imports, body, call string
		want                []string
	}{
		"its own extension":               {"p.bind,p.pScope", "pScope { bind() }", "bind", []string{bind}},
		"extension of the other type":     {"p.bind,q.qScope", "outer { qScope { bind() } }", "bind", []string{outer}},
		"the same, no member":             {"r.raise,q.qScope", "qScope { raise() }", "raise", []string{"r/Imported.kt::Effect.raise"}},
		"imported types":                  {"r.raise,r.imported", "imported { raise() }", "raise", []string{"r/Imported.kt::Effect.raise"}},
		"package written out":             {"p.bind,r.written", "outer { written { bind() } }", "bind", []string{outer}},
		"renamed types":                   {"s.raise,s.renamed", "renamed { raise() }", "raise", []string{"s/Renamed.kt::E.raise"}},
		"renamed, extension of the other": {"p.bind,s.renamed", "outer { renamed { bind() } }", "bind", []string{outer}},
		"on an imported type":             {"p.bind,p.Effect", "outer { Effect().apply { bind() } }", "bind", []string{bind}},
		"on the other imported type":      {"p.bind,q.Effect", "outer { Effect().apply { bind() } }", "bind", []string{outer}},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			builderWriteTree(t, root, files)
			imports := "import " + strings.ReplaceAll(tc.imports, ",", "\nimport ")
			writeFileMk(t, filepath.Join(root, "app", "Main.kt"), "package app\n\n"+imports+"\n\nclass Outer { fun bind() = \"outer\" }\n\nfun outer(block: Outer.() -> Any) {}\n\nfun main() {\n    "+tc.body+"\n}\n")
			g, _ := kotlinLambdaIndex(t, root)
			require.Equal(t, tc.want, kotlinTargetsOf(g, tc.call))
		})
	}
}
