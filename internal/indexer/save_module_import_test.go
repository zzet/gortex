//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"path/filepath"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

// A save attributes Python and Dart imports of standard-library and
// third-party modules to module nodes, with their EdgeDependsOnModule edges,
// as a fresh index does: on the in-memory and SQLite stores, for a single-file
// save and for a repository-level incremental reindex.
func TestSaveAttributesModuleImports(t *testing.T) {
	const (
		a1 = "import os\nimport requests\n\n\ndef run():\n    return os.getcwd(), requests\n"
		b1 = "def g():\n    return 1\n"
		c1 = "import 'dart:async';\nimport 'package:http/http.dart';\n\nvoid main() {}\n"
	)
	files := []string{"a.py", "b.py", "c.dart"}
	steps := []struct {
		name  string
		edits map[string]string
		want  map[string][]string // file -> expected module edges after the step
	}{
		{"comment-only save", map[string]string{"a.py": "# edited\n" + a1}, map[string][]string{"a.py": {
			"depends_on_module module::pypi:requests", "depends_on_module module::python:stdlib::os",
			"imports module::pypi:requests", "imports module::python:stdlib::os",
		}}},
		{"two files importing one module", map[string]string{
			"a.py": "import json\n# edited\n" + a1,
			"b.py": "import json\n" + b1,
		}, map[string][]string{"b.py": {"depends_on_module module::python:stdlib::json", "imports module::python:stdlib::json"}}},
		{"removed import", map[string]string{"a.py": "import json\nimport os\n"}, map[string][]string{"a.py": {
			"depends_on_module module::python:stdlib::json", "depends_on_module module::python:stdlib::os",
			"imports module::python:stdlib::json", "imports module::python:stdlib::os",
		}}},
		{"dart", map[string]string{"c.dart": "// edited\n" + c1}, map[string][]string{"c.dart": {
			"depends_on_module module::dart:stdlib::async", "depends_on_module module::pub:http",
			"imports module::dart:stdlib::async", "imports module::pub:http",
		}}},
	}
	for _, storeKind := range []string{"memory", "sqlite"} {
		for _, saveKind := range []string{"file", "repo"} {
			t.Run(storeKind+"/"+saveKind, func(t *testing.T) {
				write := func(root string, contents map[string]string) {
					for rel, body := range contents {
						writeFileMk(t, filepath.Join(root, rel), body)
					}
				}
				index := func(root string) (graph.Store, func(...string)) {
					var store graph.Store = graph.New()
					if storeKind == "sqlite" {
						_, store = newSQLiteIndexer(t)
					}
					registry := newTestRegistry()
					registry.Register(languages.NewPythonExtractor())
					registry.Register(languages.NewDartExtractor())
					if saveKind == "file" {
						idx := New(store, registry, config.Default().Index, zap.NewNop())
						idx.SetRepoPrefix("repo")
						_, err := idx.Index(root)
						require.NoError(t, err)
						idx.ResolveAll()
						return store, func(paths ...string) {
							for _, path := range paths {
								require.NoError(t, idx.IndexFile(path))
							}
						}
					}
					cfg := &config.GlobalConfig{Repos: []config.RepoEntry{{Name: "repo", Path: root}}}
					cfg.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
					require.NoError(t, cfg.Save())
					manager, err := config.NewConfigManager(cfg.ConfigPath())
					require.NoError(t, err)
					mi := NewMultiIndexer(store, registry, search.NewNull(), manager, zap.NewNop())
					t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
					_, err = mi.IndexAll()
					require.NoError(t, err)
					return store, func(paths ...string) {
						_, err := mi.IncrementalReindexRepo("repo", paths)
						require.NoError(t, err)
					}
				}

				tree := map[string]string{"a.py": a1, "b.py": b1, "c.dart": c1}
				root := t.TempDir()
				write(root, tree)
				store, save := index(root)
				for _, step := range steps {
					var paths []string
					for rel, body := range step.edits {
						tree[rel] = body
						paths = append(paths, filepath.Join(root, rel))
					}
					sort.Strings(paths)
					write(root, step.edits)
					save(paths...)

					freshRoot := t.TempDir()
					write(freshRoot, tree)
					fresh, _ := index(freshRoot)
					for rel, want := range step.want {
						require.Equal(t, want, moduleEdges(fresh, "repo/"+rel), "%s: fresh index of %s", step.name, rel)
					}
					for _, rel := range files {
						require.Equal(t, moduleEdges(fresh, "repo/"+rel), moduleEdges(store, "repo/"+rel), "%s: save of %s", step.name, rel)
					}
				}
			})
		}
	}
}

func moduleEdges(g graph.Store, file string) []string {
	var out []string
	for _, e := range g.GetOutEdges(file) {
		if e.Kind == graph.EdgeImports || e.Kind == graph.EdgeDependsOnModule {
			out = append(out, string(e.Kind)+" "+e.To)
		}
	}
	sort.Strings(out)
	return out
}

// A manifest and its imports must point at the same repository's module,
// both at startup and when a save rebuilds just the import nodes.
func TestManifestModuleTargetsAfterSave(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "go.mod"), "module example.test/web\n\ngo 1.24\n\nrequire example.test/dep v1.0.0\n")
	writeFile(t, filepath.Join(root, "package.json"), `{"dependencies":{"react":"19.0.0"}}`)
	files := map[string]string{
		"app.ts":  "import React from \"react\"\nexport const view = React\n",
		"main.go": "package web\n\nimport \"example.test/dep\"\n\nfunc Run() { dep.Run() }\n",
	}
	for name, body := range files {
		writeFile(t, filepath.Join(root, name), body)
	}

	reg := newTestRegistry()
	reg.Register(languages.NewTypeScriptExtractor())
	store := graph.New()
	idx := New(store, reg, config.Default().Index, zap.NewNop())
	t.Cleanup(idx.Close)
	idx.SetRepoPrefix("web")
	_, err := idx.Index(root)
	require.NoError(t, err)
	require.NoError(t, idx.resolveAll())

	check := func() {
		t.Helper()
		imports := make(map[string][]string)
		for e := range store.EdgesByKind(graph.EdgeDependsOnModule) {
			require.NotNil(t, store.GetNode(e.To), "dangling link %s -> %s", e.From, e.To)
			from := store.GetNode(e.From)
			require.NotNil(t, from, "missing source %s", e.From)
			if from.Kind == graph.KindImport {
				imports[e.From] = append(imports[e.From], e.To)
			}
		}
		require.Equal(t, map[string][]string{
			"web/app.ts::import::react":             {"web/module::npm:react@19.0.0"},
			"web/main.go::import::example.test/dep": {"web/module::go:example.test/dep@v1.0.0"},
		}, imports)
	}
	check()
	for name, body := range files {
		path := filepath.Join(root, name)
		writeFile(t, path, "// edit\n"+body)
		require.NoError(t, idx.IndexFile(path))
	}
	check()
}
