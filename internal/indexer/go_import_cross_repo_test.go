//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"path"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
)

// A new index of several repositories links the import of a package in another
// one by the module path of its go.mod: also a package in the root folder, and
// a repository tracked under another name than its module has. The type of the
// values the package returns, and so a method call on them, follows the import.
func TestNewIndexLinksGoImportOfOtherRepository(t *testing.T) {
	for _, tc := range []struct {
		name, repo, folder, spec string
		outside                  bool
	}{
		{name: "subfolder", repo: "lib", folder: "names", spec: "example.org/lib/names"},
		{name: "root folder", repo: "lib", spec: "example.org/lib"},
		{name: "root folder under another name", repo: "tools", spec: "example.org/lib"},
		{name: "subfolder under another name", repo: "tools", folder: "names", spec: "example.org/lib/names"},
		{name: "different module, root folder", repo: "lib", spec: "github.com/someone/lib", outside: true},
		{name: "different module, subfolder", repo: "lib", folder: "names", spec: "github.com/someone/lib/names", outside: true},
	} {
		for _, backend := range []string{"memory", "sqlite"} {
			t.Run(tc.name+"/"+backend, func(t *testing.T) {
				pkg := path.Base(tc.spec)
				file := path.Join(tc.folder, "lib.go")
				trees := map[string]map[string]string{
					"app": {
						"go.mod": "module example.org/app\n\ngo 1.24\n",
						"app.go": fmt.Sprintf("package app\n\nimport %q\n\nfunc Use() {\n\tfor _, v := range %s.All() {\n\t\tv.Hello()\n\t}\n}\n", tc.spec, pkg),
					},
					tc.repo: {
						"go.mod": "module example.org/lib\n\ngo 1.24\n",
						file:     "package " + pkg + "\n\ntype V struct{}\n\nfunc (V) Hello() {}\n\nfunc All() []V { return nil }\n",
					},
				}
				mi, g, _ := goModuleLifecycleFixture(t, backend)
				mi.BeginParallelBatch()
				for _, repo := range []string{"app", tc.repo} {
					dir := t.TempDir()
					builderWriteTree(t, dir, trees[repo])
					_, err := mi.TrackRepoCtx(t.Context(), config.RepoEntry{Path: dir, Name: repo, Workspace: "shared"})
					require.NoError(t, err)
				}
				require.NoError(t, mi.RunPreEnrichResolve(t.Context(), nil, nil))
				mi.RunDeferredPassesAllResult(t.Context())
				mi.EndBatch()

				lib := tc.repo + "/" + file
				var importers, callers []string
				for _, e := range g.GetInEdges(lib) {
					if e.Kind == graph.EdgeImports {
						importers = append(importers, e.From)
					}
				}
				for _, e := range g.GetInEdges(lib + "::V.Hello") {
					if e.Kind == graph.EdgeCalls {
						callers = append(callers, e.From)
					}
				}
				require.NotNil(t, g.GetNode(lib+"::V.Hello"))
				if tc.outside {
					assert.Empty(t, importers, "files that import the package")
					assert.Empty(t, callers, "callers of Hello")
					return
				}
				assert.Equal(t, []string{"app/app.go"}, importers, "files that import the package")
				assert.Equal(t, []string{"app/app.go::Use"}, callers, "callers of Hello")
			})
		}
	}
}
