//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
)

const (
	nestedGoModuleFile = "k8s/staging/src/k8s.io/api/core/v1/types.go"
	nestedGoModuleRoot = "module k8s.io/kubernetes\n\ngo 1.24\n"
	nestedGoModule     = "module k8s.io/api\n\ngo 1.24\n"
)

func nestedGoModuleRepo(t *testing.T, name string, files map[string]string) config.RepoEntry {
	t.Helper()
	dir := t.TempDir()
	builderWriteTree(t, dir, files)
	return config.RepoEntry{Path: dir, Name: name, Workspace: "shared"}
}

func nestedGoModuleProvider(root string) map[string]string {
	files := map[string]string{
		"staging/src/k8s.io/api/go.mod":           nestedGoModule,
		"staging/src/k8s.io/api/core/v1/types.go": "package v1\n\ntype Pod struct{}\n\nfunc NewPod() *Pod { return nil }\n",
		"pkg/kubelet/kubelet.go":                  "package kubelet\n\nfunc Run() {}\n",
	}
	if root != "" {
		files["go.mod"] = root
	}
	return files
}

func nestedGoModuleCaller(importPath string) map[string]string {
	return map[string]string{
		"go.mod":  "module example.org/app\n\ngo 1.24\n",
		"main.go": "package app\n\nimport v1 \"" + importPath + "\"\n\nfunc Use() { v1.NewPod() }\n",
	}
}

// goModuleTargets returns where the imports of a file and the calls of its
// function Use lead.
func goModuleTargets(g graph.Store, file string) (imports, calls []string) {
	for _, e := range g.GetOutEdges(file) {
		if e.Kind == graph.EdgeImports {
			imports = append(imports, e.To)
		}
	}
	for _, e := range g.GetOutEdges(file + "::Use") {
		if e.Kind == graph.EdgeCalls {
			calls = append(calls, e.To)
		}
	}
	return imports, calls
}

// The path of a nested Go module needs to have nothing in common with that of
// the module in the root of its repository.
func TestGoImportOfNestedModuleOfOtherRepository(t *testing.T) {
	for _, tc := range []struct {
		name, root, spec string
		outside          bool
	}{
		{name: "nested module", root: nestedGoModuleRoot, spec: "k8s.io/api/core/v1"},
		{name: "no go.mod in the root", spec: "k8s.io/api/core/v1"},
		{name: "outside package with the same folder", root: nestedGoModuleRoot, spec: "example.net/other/core/v1", outside: true},
		{name: "outside package with the same end", root: nestedGoModuleRoot, spec: "example.net/k8s.io/api/core/v1", outside: true},
	} {
		for _, backend := range []string{"memory", "sqlite"} {
			for _, order := range []string{"caller first", "caller last", "batch"} {
				t.Run(tc.name+"/"+backend+"/"+order, func(t *testing.T) {
					mi, g, _ := goModuleLifecycleFixture(t, backend)
					repos := []config.RepoEntry{
						nestedGoModuleRepo(t, "app", nestedGoModuleCaller(tc.spec)),
						nestedGoModuleRepo(t, "k8s", nestedGoModuleProvider(tc.root)),
					}
					if order == "caller last" {
						slices.Reverse(repos)
					}
					if order == "batch" {
						mi.BeginParallelBatch()
					}
					for _, repo := range repos {
						_, err := mi.TrackRepoCtx(t.Context(), repo)
						require.NoError(t, err)
					}
					if order == "batch" {
						require.NoError(t, mi.RunPreEnrichResolve(t.Context(), nil, nil))
						mi.RunDeferredPassesAllResult(t.Context())
						mi.EndBatch()
					}
					imports, calls := goModuleTargets(g, "app/main.go")
					require.Len(t, imports, 1)
					require.Len(t, calls, 1)
					if tc.outside {
						assert.NotContains(t, imports[0], "k8s/")
						assert.NotContains(t, calls[0], "k8s/")
						return
					}
					assert.Equal(t, nestedGoModuleFile+"::NewPod", calls[0])
					if order == "batch" { // like any import, it isn't looked up again once it is external
						assert.Equal(t, nestedGoModuleFile, imports[0])
					}
				})
			}
		}
	}
}

// A save that adds the go.mod of a nested module, or changes its path, moves
// the calls into it.
func TestGoCallFollowsSavedNestedModule(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			mi, g, _ := goModuleLifecycleFixture(t, backend)
			files := nestedGoModuleProvider(nestedGoModuleRoot)
			delete(files, "staging/src/k8s.io/api/go.mod")
			provider := nestedGoModuleRepo(t, "k8s", files)
			for _, repo := range []config.RepoEntry{nestedGoModuleRepo(t, "app", nestedGoModuleCaller("k8s.io/api/core/v1")), provider} {
				_, err := mi.TrackRepoCtx(t.Context(), repo)
				require.NoError(t, err)
			}
			call := func() string {
				_, calls := goModuleTargets(g, "app/main.go")
				require.Len(t, calls, 1)
				return calls[0]
			}
			require.NotContains(t, call(), "k8s/")
			goMod := filepath.Join(provider.Path, "staging/src/k8s.io/api/go.mod")
			for _, save := range []struct {
				module string
				linked bool
			}{{nestedGoModule, true}, {"module example.net/renamed/api\n", false}, {nestedGoModule, true}} {
				writeFile(t, goMod, save.module)
				_, err := mi.IncrementalReindexRepo("k8s", []string{goMod})
				require.NoError(t, err)
				mi.RunGlobalResolve()
				if save.linked {
					assert.Equal(t, nestedGoModuleFile+"::NewPod", call(), save.module)
				} else {
					assert.NotContains(t, call(), "k8s/", save.module)
				}
			}
		})
	}
}

// Two checkouts of one repository have the same nested modules. Each keeps the
// links to its own.
func TestGoImportOfOwnNestedModuleStaysInItsCheckout(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			mi, g, _ := goModuleLifecycleFixture(t, backend)
			for _, name := range []string{"k8s", "k8s@task"} {
				files := nestedGoModuleProvider(nestedGoModuleRoot)
				files["main.go"] = "package main\n\nimport v1 \"k8s.io/api/core/v1\"\n\nfunc Use() { v1.NewPod() }\n"
				_, err := mi.TrackRepoCtx(t.Context(), nestedGoModuleRepo(t, name, files))
				require.NoError(t, err)
			}
			mi.RunGlobalResolve()
			for _, name := range []string{"k8s", "k8s@task"} {
				imports, calls := goModuleTargets(g, name+"/main.go")
				file := name + "/staging/src/k8s.io/api/core/v1/types.go"
				assert.Equal(t, []string{file}, imports)
				assert.Equal(t, []string{file + "::NewPod"}, calls)
			}
		})
	}
}
