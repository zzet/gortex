//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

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

// A save that adds the go.mod of a nested module, changes its path or deletes it
// moves the calls into it.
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
			}{{nestedGoModule, true}, {"module example.net/renamed/api\n", false}, {nestedGoModule, true}, {"", false}, {nestedGoModule, true}} {
				if save.module == "" {
					require.NoError(t, os.Remove(goMod))
				} else {
					writeFile(t, goMod, save.module)
				}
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
// links to its own, also from one nested module to another.
func TestGoImportOfOwnNestedModuleStaysInItsCheckout(t *testing.T) {
	const caller = "package main\n\nimport v1 \"example.net/kit/api/v1\"\n\nfunc Use() { v1.NewPod(); v1.Take(v1.Get()); v1.Take(v1.Get().Size) }\n"
	for _, layout := range []struct{ name, root, folder string }{
		{"folder like the module path", nestedGoModuleRoot, "src/example.net/kit/api"},
		{"other folder", nestedGoModuleRoot, "libs/first"},
		{"other folder, no go.mod in the root", "", "libs/first"},
	} {
		for _, backend := range []string{"memory", "sqlite"} {
			for _, batch := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/batch=%t", layout.name, backend, batch), func(t *testing.T) {
					mi, g, _ := goModuleLifecycleFixture(t, backend)
					checkouts := []string{"k8s", "k8s@task"}
					if batch {
						mi.BeginParallelBatch()
					}
					for _, name := range checkouts {
						files := map[string]string{
							"cmd/main.go":                 caller,
							"libs/client/go.mod":          "module example.net/kit/client\n",
							"libs/client/client.go":       caller,
							layout.folder + "/go.mod":     "module example.net/kit/api\n",
							layout.folder + "/v1/type.go": "package v1\n\ntype Pod struct{ Size *Pod }\n\nfunc NewPod() {}\n\nfunc Get() *Pod { return nil }\n\nfunc Take(p *Pod) {}\n",
						}
						if layout.root != "" {
							files["go.mod"] = layout.root
						}
						_, err := mi.TrackRepoCtx(t.Context(), nestedGoModuleRepo(t, name, files))
						require.NoError(t, err)
					}
					if batch {
						require.NoError(t, mi.RunPreEnrichResolve(t.Context(), nil, nil))
						mi.RunDeferredPassesAllResult(t.Context())
						mi.EndBatch()
					}
					mi.RunGlobalResolve()
					for _, name := range checkouts {
						file := name + "/" + layout.folder + "/v1/type.go"
						for _, from := range []string{"/cmd/main.go", "/libs/client/client.go"} {
							imports, calls := goModuleTargets(g, name+from)
							assert.Equal(t, []string{file}, imports, name+from)
							assert.Subset(t, calls, []string{file + "::NewPod", file + "::Take", file + "::Get"}, name+from)
						}
					}
					for _, e := range g.AllEdges() {
						if owner := graph.RepoPrefixOfID(e.FilePath); owner != "" {
							for _, end := range []string{e.From, e.To} {
								if n := g.GetNode(end); n != nil && n.RepoPrefix != "" {
									assert.Equal(t, owner, n.RepoPrefix, "%s: %s -> %s", e.Kind, e.From, e.To)
								}
							}
						}
					}
				})
			}
		}
	}
}

// Modules that no import can mean don't change where imports of the root module
// lead.
func TestGoImportSkipsUnusableNestedModules(t *testing.T) {
	for _, tc := range []struct{ name, folder, module, spec, want string }{
		{"path of the root module", "old", "example.org/kit", "example.org/kit/names", "kit/names/names.go"},
		{"testdata", "testdata/api", "example.net/api", "example.net/api/names", ""},
		{"vendor", "vendor/example.net/other", "example.net/api", "example.net/api/names", ""},
		{"folder with a dot", ".cache/api", "example.net/api", "example.net/api/names", ""},
		{"folder with an underscore", "_old/api", "example.net/api", "example.net/api/names", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mi, g, _ := goModuleLifecycleFixture(t, "memory")
			mi.BeginParallelBatch()
			const names = "package names\n\nfunc NewPod() {}\n"
			for _, repo := range []config.RepoEntry{
				nestedGoModuleRepo(t, "app", nestedGoModuleCaller(tc.spec)),
				nestedGoModuleRepo(t, "kit", map[string]string{
					"go.mod":                      "module example.org/kit\n",
					"names/names.go":              names,
					tc.folder + "/go.mod":         "module " + tc.module + "\n",
					tc.folder + "/names/names.go": names,
				}),
			} {
				_, err := mi.TrackRepoCtx(t.Context(), repo)
				require.NoError(t, err)
			}
			require.NoError(t, mi.RunPreEnrichResolve(t.Context(), nil, nil))
			mi.RunDeferredPassesAllResult(t.Context())
			mi.EndBatch()
			imports, calls := goModuleTargets(g, "app/main.go")
			require.Len(t, imports, 1)
			require.Len(t, calls, 1)
			if tc.want == "" {
				assert.NotContains(t, imports[0], "kit/")
				assert.NotContains(t, calls[0], "kit/")
				return
			}
			assert.Equal(t, tc.want, imports[0])
			assert.Equal(t, tc.want+"::NewPod", calls[0])
		})
	}
}

// A save looks for a go.mod only around its own files. The repository is
// searched again after a full index.
func TestSaveDoesNotSearchForGoModules(t *testing.T) {
	mi, _, _ := goModuleLifecycleFixture(t, "memory")
	entry := nestedGoModuleRepo(t, "k8s", nestedGoModuleProvider(nestedGoModuleRoot))
	_, err := mi.TrackRepoCtx(t.Context(), entry)
	require.NoError(t, err)
	modules := func() map[string]string {
		mi.goModuleMu.Lock()
		mi.goModuleChecked = time.Time{}
		mi.goModuleMu.Unlock()
		return mi.trackedGoModules()
	}
	before := map[string]string{"k8s": "k8s.io/kubernetes", "k8s/staging/src/k8s.io/api": "k8s.io/api"}
	require.Equal(t, before, modules())

	writeFile(t, filepath.Join(entry.Path, "pkg/kubelet/go.mod"), "module example.net/kubelet\n")
	main := filepath.Join(entry.Path, "cmd/tool/main.go")
	require.NoError(t, os.MkdirAll(filepath.Join(filepath.Dir(main), "sub"), 0o755))
	writeFile(t, main, "package main\n")
	_, err = mi.IncrementalReindexRepo("k8s", []string{main})
	require.NoError(t, err)
	assert.Equal(t, before, modules())

	// The first Go file of a folder finds a go.mod that was already there.
	writeFile(t, filepath.Join(entry.Path, "cmd/tool/sub/go.mod"), "module example.net/sub\n")
	sub := filepath.Join(entry.Path, "cmd/tool/sub/sub.go")
	writeFile(t, sub, "package sub\n")
	_, err = mi.IncrementalReindexRepo("k8s", []string{sub})
	require.NoError(t, err)
	before["k8s/cmd/tool/sub"] = "example.net/sub"
	assert.Equal(t, before, modules())

	_, err = mi.IndexRepo("k8s")
	require.NoError(t, err)
	before["k8s/pkg/kubelet"] = "example.net/kubelet"
	assert.Equal(t, before, modules())
}
