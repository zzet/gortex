package resolver

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

// A bare Go name never means a method, whether the method is in the same file,
// the same package or another one, nor a function of another package: `append`
// and `len` are the builtins, for the call and for the values passed to it,
// `count` and `flush` are the caller's own variables, and `any` is a type.
func TestGoBareNameMeansAFunctionOfItsPackage(t *testing.T) {
	const (
		use = "package use\n\n" +
			"func Use(ids []int, id int) []int {\n" +
			"\tids = append(ids, id)\n" +
			"\tcount := len(ids)\n" +
			"\tflush := func(n int) { show(n) }\n" +
			"\tflush(count)\n" +
			"\tshow(count)\n" +
			"\tvar last any\n" +
			"\t_ = last\n" +
			"\treturn ids\n" +
			"}\n\n" +
			"func show(n int) {}\n"
		methods = "\ntype spool struct{}\n\n" +
			"func (spool) append(ids []int, id int) {}\n\n" +
			"func (spool) len(ids []int) {}\n\n" +
			"func (spool) count() {}\n\n" +
			"func (spool) flush(n int) {}\n\n" +
			"func (spool) any() {}\n"
	)
	for name, files := range map[string]map[string]string{
		"same file":     {"use/use.go": use + methods},
		"same package":  {"use/use.go": use, "use/spool.go": "package use\n" + methods},
		"other package": {"use/use.go": use, "spool/spool.go": "package spool\n" + methods},
		"functions of another package": {"use/use.go": use, "spool/spool.go": "package spool\n" +
			strings.ReplaceAll(methods, "func (spool) ", "func ") + "\nfunc show(n int) {}\n"},
	} {
		t.Run(name, func(t *testing.T) {
			g := graph.New()
			for path, text := range files {
				result, err := languages.NewGoExtractor().Extract(path, []byte(text))
				require.NoError(t, err)
				g.AddBatch(result.Nodes, result.Edges)
			}
			New(g).ResolveAll()

			calls, passed, types := map[int]string{}, 0, 0
			for _, e := range g.AllEdges() {
				if e.FilePath != "use/use.go" || e.Line < 4 || e.Line > 11 {
					continue
				}
				target, _, _ := strings.Cut(e.To, "#param:")
				if n := g.GetNode(target); n != nil && (n.Kind == graph.KindMethod || strings.HasPrefix(n.FilePath, "spool/")) {
					t.Errorf("line %d: %s -%s-> %s", e.Line, e.From, e.Kind, e.To)
				}
				switch {
				case e.Kind == graph.EdgeCalls && e.From == "use/use.go::Use":
					calls[e.Line] = e.To
				case e.Kind == graph.EdgeArgOf && e.Line == 4:
					passed++
					require.Equal(t, "builtin::go::append", e.To, "value passed by %s", e.From)
				case e.Kind == graph.EdgeReferences && e.Line == 9:
					types++
				}
			}
			require.NotZero(t, passed)
			require.NotZero(t, types)
			require.Equal(t, "builtin::go::append", calls[4])
			require.Equal(t, "builtin::go::len", calls[5])
			require.Equal(t, "unresolved::flush", calls[7])
			require.Equal(t, "use/use.go::show", calls[8])
		})
	}
}

// The cross-repository pass binds a bare Go name to a function of an imported
// repository (a dot import), but to no method, neither there nor in the
// caller's own package when the package guard took the call back.
func TestCrossRepoGoBareNameTakesNoMethod(t *testing.T) {
	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: "app/use.go", Kind: graph.KindFile, Name: "use.go", FilePath: "app/use.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/use.go::Use", Kind: graph.KindFunction, Name: "Use", FilePath: "app/use.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/spool.go::spool.wait", Kind: graph.KindMethod, Name: "wait", FilePath: "app/spool.go", RepoPrefix: "app", Language: "go"},
		{ID: "lib/spool.go", Kind: graph.KindFile, Name: "spool.go", FilePath: "lib/spool.go", RepoPrefix: "lib", Language: "go"},
		{ID: "lib/spool.go::Spool.flush", Kind: graph.KindMethod, Name: "flush", FilePath: "lib/spool.go", RepoPrefix: "lib", Language: "go"},
		{ID: "lib/spool.go::Drain", Kind: graph.KindFunction, Name: "Drain", FilePath: "lib/spool.go", RepoPrefix: "lib", Language: "go"},
	}, []*graph.Edge{
		{From: "app/use.go", To: "lib/spool.go", Kind: graph.EdgeImports, FilePath: "app/use.go", Line: 1},
		{From: "app/use.go::Use", To: "unresolved::Drain", Kind: graph.EdgeCalls, FilePath: "app/use.go", Line: 4},
		{From: "app/use.go::Use", To: "unresolved::flush", Kind: graph.EdgeCalls, FilePath: "app/use.go", Line: 5},
		{From: "app/use.go::Use", To: "unresolved::wait", Kind: graph.EdgeCalls, FilePath: "app/use.go", Line: 6, Meta: map[string]any{"guard_reverted": true}},
	})
	NewCrossRepo(g).ResolveAll()

	got := map[int]string{}
	for _, e := range g.GetOutEdges("app/use.go::Use") {
		if e.Kind == graph.EdgeCalls {
			got[e.Line] = e.To
		}
	}
	require.Equal(t, map[int]string{4: "lib/spool.go::Drain", 5: "unresolved::flush", 6: "unresolved::wait"}, got)
}
