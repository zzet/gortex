//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

// A Go import names a module's package, so a local folder that only shares the
// import's last path segment must never stand in for it, whatever replace
// directives or go.work the repository has.
func TestGoImportBindsOnlyToItsModule(t *testing.T) {
	const (
		root       = "module example.test/app\n\ngo 1.23\n"
		mcpGo      = "github.com/mark3labs/mcp-go/mcp"
		needsMCPGo = "\nrequire github.com/mark3labs/mcp-go v0.43.0\n"
		// Any replace directive used to leave every import of the module to
		// the folder-name guess, not only the imports it names.
		replaceOther = "\nreplace example.test/other => ./third_party/other\n"
	)
	localMCP := map[string]string{"internal/mcp/server.go": "package mcp\n"}
	for _, tc := range []struct {
		name, importer, spec string
		files                map[string]string
		want                 string // repo-relative file, or a target outside the repository
		external             bool
	}{
		{
			name: "external module next to a same-named folder", spec: mcpGo,
			files: with(localMCP, "go.mod", root+needsMCPGo+replaceOther),
			want:  "dep::github.com/mark3labs/mcp-go", external: true,
		},
		{
			name: "standard library next to a same-named folder", spec: "database/sql",
			files: map[string]string{"go.mod": root + replaceOther, "internal/sql/sql.go": "package sql\n"},
			want:  "external::database/sql", external: true,
		},
		{
			name: "same-named folder without Go files", spec: mcpGo,
			files: map[string]string{"go.mod": root + needsMCPGo, "docs/mcp/tool.py": "DEBUG = True\n"},
			want:  "dep::github.com/mark3labs/mcp-go", external: true,
		},
		{
			name: "module replaced by one outside the repository", spec: "example.test/lib/mcp",
			files: with(localMCP, "go.mod", root+"\nreplace example.test/lib => ../lib\n"),
			want:  "external::example.test/lib/mcp", external: true,
		},
		{
			name: "external module inside a workspace", spec: mcpGo, importer: "app/main.go",
			files: map[string]string{
				"go.work":           "go 1.23\n\nuse (\n\t./app\n\t./lib\n)\n",
				"app/go.mod":        root,
				"lib/go.mod":        "module example.test/lib\n\ngo 1.23\n",
				"lib/mcp/server.go": "package mcp\n",
			},
			want: "external::" + mcpGo, external: true,
		},
		{
			name: "own package", spec: "example.test/app/internal/mcp",
			files: with(localMCP, "go.mod", root+replaceOther, "cmd/mcp/main.go", "package main\n"),
			want:  "internal/mcp/server.go",
		},
		{
			name: "module replaced by a local folder", spec: "example.test/atomicfile",
			files: map[string]string{
				"go.mod":                                root + "\nreplace example.test/atomicfile => ./internal/thirdparty/atomicfile\n",
				"internal/atomicfile/other.go":          "package atomicfile\n",
				"internal/thirdparty/atomicfile/go.mod": "module example.test/atomicfile\n\ngo 1.23\n",
				"internal/thirdparty/atomicfile/a.go":   "package atomicfile\n",
			},
			want: "internal/thirdparty/atomicfile/a.go",
		},
		{
			name: "package of a module replaced by a local folder", spec: "example.test/lib/config",
			files: map[string]string{
				"go.mod":                   root + "\nreplace example.test/lib => ./forks/lib\n",
				"config/config.go":         "package config\n",
				"forks/lib/go.mod":         "module example.test/fork\n\ngo 1.23\n",
				"forks/lib/config/load.go": "package config\n",
			},
			want: "forks/lib/config/load.go",
		},
		{
			name: "nested module replacing its parent", spec: "example.test/app/config", importer: "examples/main.go",
			files: map[string]string{
				"go.mod":                    root,
				"config/config.go":          "package config\n",
				"examples/go.mod":           "module example.test/examples\n\ngo 1.23\n\nreplace example.test/app => ../\n",
				"examples/config/config.go": "package config\n",
			},
			want: "config/config.go",
		},
		{
			name: "nested module without a replace", spec: "example.test/lib/config",
			files: map[string]string{
				"go.mod":               root + replaceOther,
				"config/config.go":     "package config\n",
				"lib/go.mod":           "module example.test/lib\n\ngo 1.23\n",
				"lib/config/config.go": "package config\n",
			},
			want: "lib/config/config.go",
		},
		{
			name: "module of the same workspace", spec: "example.test/lib/config", importer: "app/main.go",
			files: map[string]string{
				"go.work":              "go 1.23\n\nuse (\n\t./app\n\t./lib\n)\n",
				"app/go.mod":           root,
				"app/config/config.go": "package config\n",
				"lib/go.mod":           "module example.test/lib\n\ngo 1.23\n",
				"lib/config/config.go": "package config\n",
			},
			want: "lib/config/config.go",
		},
		{
			name: "module replaced by the workspace", spec: "example.test/lib/config", importer: "app/main.go",
			files: map[string]string{
				"go.work":                 "go 1.23\n\nuse ./app\n\nreplace example.test/lib => ./forks/lib\n",
				"app/go.mod":              root + "\nreplace example.test/lib => ../old/lib\n",
				"old/lib/go.mod":          "module example.test/lib\n\ngo 1.23\n",
				"old/lib/config/old.go":   "package config\n",
				"forks/lib/go.mod":        "module example.test/lib\n\ngo 1.23\n",
				"forks/lib/config/new.go": "package config\n",
			},
			want: "forks/lib/config/new.go",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			importer := tc.importer
			if importer == "" {
				importer = "main.go"
			}
			builderWriteTree(t, dir, with(tc.files, importer, fmt.Sprintf("package main\n\nimport _ %q\n", tc.spec)))
			g := graph.New()
			reg := parser.NewRegistry()
			languages.RegisterAll(reg)
			cfg := config.Default().Index
			cfg.Workers = 2
			idx := New(g, reg, cfg, zap.NewNop())
			idx.SetRepoPrefix("repo")
			_, err := idx.Index(dir)
			require.NoError(t, err)
			idx.ResolveAll()

			want := tc.want
			if !tc.external {
				want = "repo/" + want
			}
			require.Equal(t, []string{want}, goImportTargets(g, "repo/"+importer))
		})
	}
}

// Rejecting the caller's own same-named folder must leave the import to the
// tracked repository that has the module.
func TestGoImportOfTrackedRepositoryIgnoresOwnFolder(t *testing.T) {
	mi, g, repos := goModuleLifecycleFixture(t, "memory")
	caller, library := repos[0], repos[1]
	library.Name = "library"
	builderWriteTree(t, caller.Path, map[string]string{
		"go.mod":           "module example.org/caller\n\nreplace example.org/other => ./other\n",
		"main.go":          "package caller\n\nimport _ \"example.org/library/config\"\n",
		"config/config.go": "package config\n",
	})
	builderWriteTree(t, library.Path, map[string]string{
		"go.mod":           "module example.org/library\n",
		"config/config.go": "package config\n",
	})
	for _, entry := range []config.RepoEntry{library, caller} {
		_, err := mi.TrackRepoCtx(t.Context(), entry)
		require.NoError(t, err)
	}
	mi.RunGlobalResolve()
	require.Equal(t, []string{"library/config/config.go"}, goImportTargets(g, "a/main.go"))
}

// An incremental build sees only part of the repository, and must still reach
// the bindings a clean index gives.
func TestGoImportBindingSurvivesIncrementalBuild(t *testing.T) {
	const importer = `package app

import (
	_ "database/sql"
	_ "example.test/app/internal/mcp"
	_ "example.test/lib/config"
	_ "github.com/mark3labs/mcp-go/mcp"
)
`
	before := map[string]string{
		"go.mod": "module example.test/app\n\ngo 1.23\n\nrequire github.com/mark3labs/mcp-go v0.43.0\n" +
			"\nreplace example.test/lib => ./forks/lib\n",
		"main.go":                  importer,
		"config/config.go":         "package config\n",
		"internal/mcp/server.go":   "package mcp\n",
		"internal/sql/sql.go":      "package sql\n",
		"forks/lib/go.mod":         "module example.test/fork\n",
		"forks/lib/config/load.go": "package config\n",
	}
	want := []string{
		"dep::github.com/mark3labs/mcp-go",
		"external::database/sql",
		builderRepoPrefix + "/forks/lib/config/load.go",
		builderRepoPrefix + "/internal/mcp/server.go",
	}
	for _, tc := range []struct {
		name, importer, edited, body string
	}{
		{"importer edited", "main.go", "main.go", importer + "\nfunc Added() {}\n"},
		{"importer added", "extra.go", "extra.go", importer},
		{"imported package edited", "main.go", "forks/lib/config/load.go", "package config\n\nfunc Load() {}\n"},
		{"same-named folder edited", "main.go", "internal/sql/sql.go", "package sql\n\nfunc Open() {}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := buildClosureCase(t, before, with(before, tc.edited, tc.body))
			file := builderRepoPrefix + "/" + tc.importer
			require.ElementsMatch(t, want, goImportTargets(c.flat, file), "clean index")
			require.ElementsMatch(t, want, goImportTargets(c.composed, file), "incremental build")
		})
	}
}

func goImportTargets(g graph.Reader, file string) []string {
	var targets []string
	for _, edge := range g.GetOutEdges(file) {
		if edge.Kind == graph.EdgeImports {
			targets = append(targets, filepath.ToSlash(edge.To))
		}
	}
	return targets
}

// with returns files plus the given path and content pairs.
func with(files map[string]string, pairs ...string) map[string]string {
	out := make(map[string]string, len(files)+len(pairs)/2)
	for name, body := range files {
		out[name] = body
	}
	for i := 0; i+1 < len(pairs); i += 2 {
		out[pairs[i]] = pairs[i+1]
	}
	return out
}
