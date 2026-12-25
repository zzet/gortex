package resolver

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/zzet/gortex/internal/graph"
)

// A Go package selector binds inside its repository only to a folder that can
// hold the imported package, whatever the order of the candidates.
func TestGoExternMatchesWholeFolderNames(t *testing.T) {
	const module = "example.test/app"
	for _, tc := range []struct {
		name, module, importPath string
		dirs                     []string
		want                     string
	}{
		{"name ends like the package", "", "path", []string{"internal/graphpath"}, ""},
		{"standard library, same last name", "", "go/parser", []string{"internal/parser"}, ""},
		{"standard library, whole path below a folder", "", "path", []string{"internal/path"}, ""},
		{"standard library sources", "", "go/parser", []string{"internal/parser", "src/go/parser"}, "src/go/parser"},
		{"longest match", "", "k8s.io/kubernetes/pkg/scheduler/testing", []string{"api/pod/testing", "scheduler/testing"}, "scheduler/testing"},
		{"longest match first", "", "k8s.io/kubernetes/pkg/scheduler/testing", []string{"scheduler/testing", "api/pod/testing"}, "scheduler/testing"},
		{"only the last name", "", "example.test/x/testing", []string{"api/testing"}, "api/testing"},
		{"two equal matches", "", "example.test/x/testing", []string{"api/testing", "scheduler/testing"}, ""},
		{"vendored", "", "example.test/dep/pkg", []string{"internal/pkg", "vendor/example.test/dep/pkg"}, "vendor/example.test/dep/pkg"},
		{"module known, vendored", module, "example.test/dep/pkg", []string{"internal/pkg", "vendor/example.test/dep/pkg"}, "vendor/example.test/dep/pkg"},
		{"module known, own package", module, module + "/a/pkg", []string{"b/pkg", "a/pkg"}, "a/pkg"},
		{"module known, other folder", module, module + "/a/pkg", []string{"b/pkg"}, ""},
	} {
		for _, prefix := range []string{"", "repo"} {
			t.Run(tc.name+"/"+prefix, func(t *testing.T) {
				at := func(path string) string {
					if prefix == "" {
						return path
					}
					return prefix + "/" + path
				}
				caller := &graph.Node{ID: at("use/use.go::Call"), Name: "Call", Kind: graph.KindFunction, RepoPrefix: prefix, FilePath: at("use/use.go"), Language: "go"}
				nodes := []*graph.Node{caller}
				var candidates []*graph.Node
				for _, dir := range tc.dirs {
					for _, file := range []string{"/a.go", "/b.go"} { // one version per platform is no second package
						candidates = append(candidates, &graph.Node{ID: at(dir + file + "::Use"), Name: "Use", Kind: graph.KindFunction, RepoPrefix: prefix, FilePath: at(dir + file), Language: "go"})
					}
				}
				g := graph.New()
				g.AddBatch(append(nodes, candidates...), nil)
				r := New(g)
				if tc.module != "" {
					r.SetGoModules(map[string]string{prefix: tc.module})
				}
				e := &graph.Edge{From: caller.ID, To: "unresolved::extern::" + tc.importPath + "::Use", Kind: graph.EdgeCalls, FilePath: caller.FilePath, Line: 5}
				scope, _ := r.resolverNameScopeForEdge(e, "")
				r.nodesByExternLanguageName = map[string]map[string][]*graph.Node{scope.languageKey: {"Use": candidates}}
				var stats ResolveStats
				r.resolveExtern(e, tc.importPath+"::Use", &stats)
				if tc.want == "" {
					assert.Equal(t, 1, stats.External, e.To)
					assert.Nil(t, g.GetNode(e.To), e.To)
					return
				}
				assert.Equal(t, at(tc.want+"/a.go::Use"), e.To)
			})
		}
	}
}

func TestCommonTrailingSegments(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want int
	}{
		{"internal/graph", "example.com/p/internal/graph", 2},
		{"graph", "graph", 1},
		{"a/graph", "b/graph", 1},
		{"internal/graphpath", "path", 0},
		{"path", "graph/path/x", 0},
		{"", "path", 0},
	} {
		if got := commonTrailingSegments(tc.a, tc.b); got != tc.want {
			t.Errorf("commonTrailingSegments(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}
