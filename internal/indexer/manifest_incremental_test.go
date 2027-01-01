//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/modules"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

func manifestTestRegistry() *parser.Registry {
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	return reg
}

func openManifestTestIndexer(t *testing.T, root, prefix string, cfg config.IndexConfig) (*Indexer, *store_sqlite.Store) {
	t.Helper()
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	idx := New(store, manifestTestRegistry(), cfg, zap.NewNop())
	idx.SetRepoPrefix(prefix)
	_, err = idx.Index(root)
	require.NoError(t, err)
	return idx, store
}

func writeManifestTree(t *testing.T, root string, files map[string]string, mtime time.Time) {
	t.Helper()
	for rel, content := range files {
		abs := filepath.Join(root, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0o755))
		require.NoError(t, os.WriteFile(abs, []byte(content), 0o644))
		if !mtime.IsZero() {
			require.NoError(t, os.Chtimes(abs, mtime, mtime))
		}
	}
}

func assertGraphMatchesFreshManifestState(t *testing.T, got, want graph.Reader, label string) {
	t.Helper()
	assert.Equal(t, collectGraphEdges(want, graph.EdgeDependsOnModule), collectGraphEdges(got, graph.EdgeDependsOnModule), "%s: depends_on_module", label)
	assert.Equal(t, collectGraphNodes(want, graph.KindModule), collectGraphNodes(got, graph.KindModule), "%s: module nodes", label)
	assert.Equal(t, collectGraphEdges(want, graph.EdgePackageWorkspaceMember), collectGraphEdges(got, graph.EdgePackageWorkspaceMember), "%s: package_workspace_member", label)
	assert.Equal(t, collectWorkspaceRootIDs(want), collectWorkspaceRootIDs(got), "%s: workspace root nodes", label)
}

func collectCoChangeEdges(r graph.Reader) []string {
	var out []string
	for _, e := range r.AllEdges() {
		if e.Kind == graph.EdgeCoChange {
			out = append(out, e.From+" -> "+e.To)
		}
	}
	sort.Strings(out)
	return out
}

func TestManifestIncrementalParsedRootManifests(t *testing.T) {
	cases := []struct {
		name      string
		manifest  string
		initial   map[string]string
		updated   string
		oldModule string
		newModule string
		wantMeta  string // optional KindFile Meta key that must be preserved/updated
		wantVal   string
	}{
		{
			name:     "package.json",
			manifest: "package.json",
			initial: map[string]string{
				"package.json": `{"name":"app","dependencies":{"react":"19.0.0"},"devDependencies":{"mocha":"10.0.0"}}`,
				"index.ts":     "import React from 'react'\nexport const x = React\n",
			},
			updated:   `{"name":"app","dependencies":{"react":"19.1.0"},"devDependencies":{"mocha":"10.1.0"}}`,
			oldModule: modules.ModuleNodeID("npm", "react", "19.0.0"),
			newModule: modules.ModuleNodeID("npm", "react", "19.1.0"),
		},
		{
			name:     "package-lock.json",
			manifest: "package-lock.json",
			initial: map[string]string{
				"package-lock.json": `{"name":"app","lockfileVersion":3,"packages":{"":{"name":"app"},"node_modules/lodash":{"version":"4.17.20"}}}`,
				"index.ts":          "import lodash from 'lodash'\nexport const x = lodash\n",
			},
			updated:   `{"name":"app","lockfileVersion":3,"packages":{"":{"name":"app"},"node_modules/lodash":{"version":"4.17.21"}}}`,
			oldModule: modules.ModuleNodeID("npm", "lodash", "4.17.20"),
			newModule: modules.ModuleNodeID("npm", "lodash", "4.17.21"),
		},
		{
			name:     "pnpm-lock.yaml",
			manifest: "pnpm-lock.yaml",
			initial: map[string]string{
				"pnpm-lock.yaml": "lockfileVersion: '6.0'\npackages:\n  /lodash@4.17.20:\n    resolution: {integrity: sha512-a}\n",
				"index.ts":       "import lodash from 'lodash'\nexport const x = lodash\n",
			},
			updated:   "lockfileVersion: '6.0'\npackages:\n  /lodash@4.17.21:\n    resolution: {integrity: sha512-b}\n",
			oldModule: modules.ModuleNodeID("npm", "lodash", "4.17.20"),
			newModule: modules.ModuleNodeID("npm", "lodash", "4.17.21"),
		},
		{
			name:     "pyproject.toml",
			manifest: "pyproject.toml",
			initial: map[string]string{
				"pyproject.toml": "[project]\nname = \"app\"\ndependencies = [\"requests==2.31.0\"]\n",
				"app.py":         "import requests\n",
			},
			updated:   "[project]\nname = \"app\"\ndependencies = [\"requests==2.32.0\"]\n",
			oldModule: modules.ModuleNodeID("pypi", "requests", "==2.31.0"),
			newModule: modules.ModuleNodeID("pypi", "requests", "==2.32.0"),
		},
		{
			name:     "requirements.txt",
			manifest: "requirements.txt",
			initial: map[string]string{
				"requirements.txt": "requests==2.31.0\n",
				"app.py":           "import requests\n",
			},
			updated:   "requests==2.32.0\n",
			oldModule: modules.ModuleNodeID("pypi", "requests", "==2.31.0"),
			newModule: modules.ModuleNodeID("pypi", "requests", "==2.32.0"),
		},
		{
			name:     "Cargo.toml",
			manifest: "Cargo.toml",
			initial: map[string]string{
				"Cargo.toml": "[package]\nname = \"my-app\"\nversion = \"0.1.0\"\n\n[dependencies]\nserde = \"1.0.0\"\n",
				"src/lib.rs": "pub fn f() {}\n",
			},
			updated:   "[package]\nname = \"my-app\"\nversion = \"0.1.0\"\n\n[dependencies]\nserde = \"1.0.200\"\n",
			oldModule: modules.ModuleNodeID("cargo", "serde", "1.0.0"),
			newModule: modules.ModuleNodeID("cargo", "serde", "1.0.200"),
			wantMeta:  "cargo_library_name",
			wantVal:   "my_app",
		},
		{
			name:     "pom.xml",
			manifest: "pom.xml",
			initial: map[string]string{
				"pom.xml": `<?xml version="1.0"?><project><groupId>com.example</groupId><artifactId>app</artifactId><version>1.0.0</version><dependencies><dependency><groupId>junit</groupId><artifactId>junit</artifactId><version>4.13.1</version></dependency></dependencies></project>`,
			},
			updated:   `<?xml version="1.0"?><project><groupId>com.example</groupId><artifactId>app</artifactId><version>1.0.0</version><dependencies><dependency><groupId>junit</groupId><artifactId>junit</artifactId><version>4.13.2</version></dependency></dependencies></project>`,
			oldModule: modules.ModuleNodeID("maven", "junit:junit", "4.13.1"),
			newModule: modules.ModuleNodeID("maven", "junit:junit", "4.13.2"),
		},
		{
			name:     "composer.json",
			manifest: "composer.json",
			initial: map[string]string{
				"composer.json": `{"name":"acme/app","autoload":{"psr-4":{"App\\":"src/"}},"require":{"monolog/monolog":"^2.0"}}`,
			},
			updated:   `{"name":"acme/app","autoload":{"psr-4":{"Acme\\":"src/"}},"require":{"monolog/monolog":"^3.0"}}`,
			oldModule: modules.ModuleNodeID("composer", "monolog/monolog", "^2.0"),
			newModule: modules.ModuleNodeID("composer", "monolog/monolog", "^3.0"),
			wantMeta:  "php_autoload_roots",
			wantVal:   "Acme=>src",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tree := make(map[string]string, len(tc.initial))
			for k, v := range tc.initial {
				tree[k] = v
			}
			root := t.TempDir()
			writeManifestTree(t, root, tree, time.Time{})
			cfg := config.Default().Index
			cfg.Workers = 1
			idx, store := openManifestTestIndexer(t, root, "repo", cfg)

			manifestGraphPath := "repo/" + tc.manifest
			require.Contains(t, collectGraphNodes(store, graph.KindModule), "repo/"+tc.oldModule)

			// Seed a co_change edge to confirm it survives manifest refresh.
			coChangeEdge := &graph.Edge{
				From:     manifestGraphPath,
				To:       "repo/other.txt",
				Kind:     graph.EdgeCoChange,
				FilePath: manifestGraphPath,
			}
			store.AddBatch([]*graph.Node{{ID: "repo/other.txt", Kind: graph.KindFile, Name: "other.txt", FilePath: "repo/other.txt", RepoPrefix: "repo"}}, []*graph.Edge{coChangeEdge})
			wantCoChange := collectCoChangeEdges(store)

			// Save updated manifest.
			tree[tc.manifest] = tc.updated
			mtime := time.Now().Add(2 * time.Second)
			writeManifestTree(t, root, map[string]string{tc.manifest: tc.updated}, mtime)
			require.NoError(t, idx.IndexFile(filepath.Join(root, filepath.FromSlash(tc.manifest))))

			freshRoot := t.TempDir()
			writeManifestTree(t, freshRoot, tree, time.Time{})
			_, fresh := openManifestTestIndexer(t, freshRoot, "repo", cfg)

			assertGraphMatchesFreshManifestState(t, store, fresh, "after save")
			assert.Contains(t, collectGraphNodes(store, graph.KindModule), "repo/"+tc.newModule)
			assert.NotContains(t, collectGraphNodes(store, graph.KindModule), "repo/"+tc.oldModule)
			assert.Equal(t, wantCoChange, collectCoChangeEdges(store), "co_change edges preserved")

			fileNode := store.GetNode(manifestGraphPath)
			require.NotNil(t, fileNode)
			if tc.wantMeta != "" {
				assert.Equal(t, tc.wantVal, fileNode.Meta[tc.wantMeta])
			}
		})
	}
}

func TestManifestIncrementalParserlessLockfiles(t *testing.T) {
	cases := []struct {
		name      string
		lockfile  string
		sibling   string
		initial   map[string]string
		updated   string
		oldModule string
		newModule string
		sibModule string
	}{
		{
			name:     "yarn.lock",
			lockfile: "yarn.lock",
			sibling:  "package.json",
			initial: map[string]string{
				"package.json": `{"name":"app","dependencies":{"react":"19.0.0"}}`,
				"yarn.lock":    "lodash@^4.17.0:\n  version \"4.17.20\"\n",
				"index.ts":     "import lodash from 'lodash'\nexport const x = lodash\n",
			},
			updated:   "lodash@^4.17.0:\n  version \"4.17.21\"\n",
			oldModule: modules.ModuleNodeID("npm", "lodash", "4.17.20"),
			newModule: modules.ModuleNodeID("npm", "lodash", "4.17.21"),
			sibModule: modules.ModuleNodeID("npm", "react", "19.0.0"),
		},
		{
			name:     "composer.lock",
			lockfile: "composer.lock",
			sibling:  "composer.json",
			initial: map[string]string{
				"composer.json": `{"name":"acme/app","require":{"monolog/monolog":"^2.0"}}`,
				"composer.lock": `{"packages":[{"name":"psr/log","version":"3.0.0"}]}`,
			},
			updated:   `{"packages":[{"name":"psr/log","version":"3.0.2"}]}`,
			oldModule: modules.ModuleNodeID("composer", "psr/log", "3.0.0"),
			newModule: modules.ModuleNodeID("composer", "psr/log", "3.0.2"),
			sibModule: modules.ModuleNodeID("composer", "monolog/monolog", "^2.0"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tree := make(map[string]string, len(tc.initial))
			for k, v := range tc.initial {
				tree[k] = v
			}
			root := t.TempDir()
			writeManifestTree(t, root, tree, time.Time{})
			cfg := config.Default().Index
			cfg.Workers = 1
			idx, store := openManifestTestIndexer(t, root, "repo", cfg)

			// Cold index records mtime receipt for parserless lockfile.
			assert.Contains(t, store.LoadFileMtimes("repo"), tc.lockfile)
			assert.Contains(t, collectGraphNodes(store, graph.KindModule), "repo/"+tc.oldModule)

			// Update lockfile via IndexFile.
			tree[tc.lockfile] = tc.updated
			mtime := time.Now().Add(2 * time.Second)
			writeManifestTree(t, root, map[string]string{tc.lockfile: tc.updated}, mtime)
			require.NoError(t, idx.IndexFile(filepath.Join(root, tc.lockfile)))

			freshRoot := t.TempDir()
			writeManifestTree(t, freshRoot, tree, time.Time{})
			_, fresh := openManifestTestIndexer(t, freshRoot, "repo", cfg)
			assertGraphMatchesFreshManifestState(t, store, fresh, "after lockfile save")
			assert.Contains(t, collectGraphNodes(store, graph.KindModule), "repo/"+tc.newModule)
			assert.NotContains(t, collectGraphNodes(store, graph.KindModule), "repo/"+tc.oldModule)
			assert.Contains(t, collectGraphNodes(store, graph.KindModule), "repo/"+tc.sibModule)

			// Delete lockfile via EvictFile while sibling stays intact.
			delete(tree, tc.lockfile)
			idx.EvictFile(filepath.Join(root, tc.lockfile))
			assert.NotContains(t, collectGraphNodes(store, graph.KindModule), "repo/"+tc.newModule)
			assert.Contains(t, collectGraphNodes(store, graph.KindModule), "repo/"+tc.sibModule)

			// Restore lockfile, re-index it, then delete via IncrementalReindexRepo.
			tree[tc.lockfile] = tc.updated
			mtime = mtime.Add(2 * time.Second)
			writeManifestTree(t, root, map[string]string{tc.lockfile: tc.updated}, mtime)
			require.NoError(t, idx.IndexFile(filepath.Join(root, tc.lockfile)))
			assert.Contains(t, collectGraphNodes(store, graph.KindModule), "repo/"+tc.newModule)

			require.NoError(t, os.Remove(filepath.Join(root, tc.lockfile)))
			delete(tree, tc.lockfile)
			_, err := idx.incrementalReindexPathsMode(root, []string{tc.lockfile}, incrementalPathMode{detectDeletions: true, forceExplicitFiles: true})
			require.NoError(t, err)
			assert.NotContains(t, collectGraphNodes(store, graph.KindModule), "repo/"+tc.newModule)
			assert.Contains(t, collectGraphNodes(store, graph.KindModule), "repo/"+tc.sibModule)
		})
	}
}

func TestManifestIncrementalWorkspaceLifecycleAndMultiRepoIsolation(t *testing.T) {
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	rootA := t.TempDir()
	rootB := t.TempDir()
	treeA := map[string]string{
		"package.json":            `{"name":"a","private":true,"workspaces":["packages/*"],"dependencies":{"react":"19.0.0"}}`,
		"packages/x/package.json": `{"name":"x","version":"1.0.0"}`,
	}
	treeB := map[string]string{
		"pnpm-workspace.yaml":     "packages:\n  - 'packages/*'\n",
		"packages/y/package.json": `{"name":"y","version":"1.0.0"}`,
	}
	writeManifestTree(t, rootA, treeA, time.Time{})
	writeManifestTree(t, rootB, treeB, time.Time{})

	cfg := &config.GlobalConfig{Repos: []config.RepoEntry{
		{Name: "repoA", Path: rootA},
		{Name: "repoB", Path: rootB},
	}}
	cfg.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
	require.NoError(t, cfg.Save())
	cm, err := config.NewConfigManager(cfg.ConfigPath())
	require.NoError(t, err)
	mi := NewMultiIndexer(store, manifestTestRegistry(), search.NewNull(), cm, zap.NewNop())
	t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
	_, err = mi.IndexAll()
	require.NoError(t, err)

	wsA := "repoA/" + modules.WorkspaceRootNodeID(modules.WorkspaceNPM, ".")
	wsB := "repoB/" + modules.WorkspaceRootNodeID(modules.WorkspacePnpm, ".")
	require.Contains(t, collectWorkspaceRootIDs(store), wsA)
	require.Contains(t, collectWorkspaceRootIDs(store), wsB)

	// Add a second member in repoA.
	mtime := time.Now().Add(2 * time.Second)
	memberZ := filepath.Join(rootA, "packages/z/package.json")
	writeManifestTree(t, rootA, map[string]string{"packages/z/package.json": `{"name":"z","version":"1.0.0"}`}, mtime)
	_, err = mi.IncrementalReindexRepo("repoA", []string{memberZ})
	require.NoError(t, err)
	assert.Contains(t, collectGraphEdges(store, graph.EdgePackageWorkspaceMember), wsA+" -> repoA/packages/z/package.json")
	assert.Contains(t, collectGraphEdges(store, graph.EdgePackageWorkspaceMember), wsB+" -> repoB/packages/y/package.json")

	// Evict member z (file still exists on disk): must not re-add it.
	mi.GetIndexer("repoA").EvictFile(memberZ)
	assert.NotContains(t, collectGraphEdges(store, graph.EdgePackageWorkspaceMember), wsA+" -> repoA/packages/z/package.json")
	assert.Contains(t, collectGraphEdges(store, graph.EdgePackageWorkspaceMember), wsA+" -> repoA/packages/x/package.json")
	assert.Contains(t, collectGraphEdges(store, graph.EdgePackageWorkspaceMember), wsB+" -> repoB/packages/y/package.json")

	// Remove workspaces field from repoA root package.json: wsA disappears, wsB stays.
	mtime = mtime.Add(2 * time.Second)
	writeManifestTree(t, rootA, map[string]string{"package.json": `{"name":"a","private":true,"dependencies":{"react":"19.0.0"}}`}, mtime)
	_, err = mi.IncrementalReindexRepo("repoA", []string{filepath.Join(rootA, "package.json")})
	require.NoError(t, err)
	assert.NotContains(t, collectWorkspaceRootIDs(store), wsA)
	assert.Contains(t, collectWorkspaceRootIDs(store), wsB)
	assert.Contains(t, collectGraphNodes(store, graph.KindModule), "repoA/"+modules.ModuleNodeID("npm", "react", "19.0.0"))

	// Evict repoB root pnpm-workspace.yaml: wsB disappears.
	mi.GetIndexer("repoB").EvictFile(filepath.Join(rootB, "pnpm-workspace.yaml"))
	assert.NotContains(t, collectWorkspaceRootIDs(store), wsB)
}

func TestManifestIncrementalExtractorVersionRestate(t *testing.T) {
	root := t.TempDir()
	writeManifestTree(t, root, map[string]string{
		"package.json":            `{"name":"app","private":true,"workspaces":["packages/*"],"dependencies":{"react":"19.0.0"}}`,
		"packages/a/package.json": `{"name":"a","version":"1.0.0"}`,
	}, time.Time{})

	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	entry := config.RepoEntry{Name: "repo", Path: root}
	cm := newTestConfigManager(t)
	cm.Global().ReplaceRepos([]config.RepoEntry{entry})
	mi := NewMultiIndexer(store, manifestTestRegistry(), search.NewNull(), cm, zap.NewNop())
	_, err = mi.IndexAll()
	require.NoError(t, err)
	prior := mi.FileMtimes("repo")
	require.NoError(t, mi.Close(context.Background()))

	wsID := "repo/" + modules.WorkspaceRootNodeID(modules.WorkspaceNPM, ".")
	modID := "repo/" + modules.ModuleNodeID("npm", "react", "19.0.0")
	require.Contains(t, collectGraphNodes(store, graph.KindModule), modID)
	require.Contains(t, collectGraphEdges(store, graph.EdgePackageWorkspaceMember), wsID+" -> repo/packages/a/package.json")

	// Simulate an older stored extractor version for json so ReconcileRepoCtx restages package.json files.
	state, found, err := store.GetRepoIndexState("repo")
	require.NoError(t, err)
	require.True(t, found)
	older := extractorVersionsSnapshot()
	older["json"] = older["json"] - 1
	encoded, err := json.Marshal(older)
	require.NoError(t, err)
	state.ExtractorVersions = string(encoded)
	require.NoError(t, store.SetRepoIndexState(state))

	restarted := NewMultiIndexer(store, manifestTestRegistry(), search.NewNull(), cm, zap.NewNop())
	t.Cleanup(func() { require.NoError(t, restarted.Close(context.Background())) })
	_, err = restarted.ReconcileRepoCtx(context.Background(), entry, prior)
	require.NoError(t, err)

	assert.Contains(t, collectGraphNodes(store, graph.KindModule), modID)
	assert.Contains(t, collectGraphEdges(store, graph.EdgeDependsOnModule), "repo/package.json -> "+modID)
	assert.Contains(t, collectGraphEdges(store, graph.EdgePackageWorkspaceMember), wsID+" -> repo/packages/a/package.json")
	assert.True(t, slices.Contains(collectWorkspaceRootIDs(store), wsID))
}

func TestManifestIncrementalRespectsModulesCoverageFlag(t *testing.T) {
	root := t.TempDir()
	writeManifestTree(t, root, map[string]string{
		"package.json":            `{"name":"app","private":true,"workspaces":["packages/*"],"dependencies":{"react":"19.0.0"}}`,
		"packages/a/package.json": `{"name":"a","version":"1.0.0"}`,
	}, time.Time{})
	cfg := config.Default().Index
	cfg.Workers = 1
	disabled := false
	cfg.Coverage = config.CoverageConfig{Modules: config.DomainToggle{Enabled: &disabled}}
	idx, store := openManifestTestIndexer(t, root, "repo", cfg)

	mtime := time.Now().Add(2 * time.Second)
	writeManifestTree(t, root, map[string]string{
		"package.json": `{"name":"app","private":true,"workspaces":["packages/*"],"dependencies":{"react":"19.1.0"}}`,
	}, mtime)
	require.NoError(t, idx.IndexFile(filepath.Join(root, "package.json")))
	assert.Empty(t, collectGraphNodes(store, graph.KindModule))
	assert.Empty(t, collectGraphEdges(store, graph.EdgeDependsOnModule))
	assert.Empty(t, collectGraphEdges(store, graph.EdgePackageWorkspaceMember))
	assert.Empty(t, collectWorkspaceRootIDs(store))
}

func TestManifestSaveTransitions(t *testing.T) {
	const rootJSON = `{"name":"app","workspaces":["packages/*"],"dependencies":{"react":"19.0.0"}}`
	const lock = `{"lockfileVersion":3,"packages":{"node_modules/react":{"version":"19.0.0"}}}`
	for _, tc := range []struct {
		name, path string
		initial    map[string]string
		edits      []string
	}{
		{"npm", "package.json", map[string]string{"package.json": rootJSON, "packages/x/package.json": `{"name":"x"}`, "index.ts": "import React from 'react'\nexport const x=React\n"}, []string{`{"name":"app","workspaces":["packages/*"]}`, rootJSON, "", rootJSON}},
		{"shared", "package-lock.json", map[string]string{"package.json": rootJSON, "package-lock.json": lock, "index.ts": "import React from 'react'\nexport const x=React\n"}, []string{strings.Replace(lock, "19.0.0", "20.0.0", 1), lock, "", lock}},
		{"go", "go.mod", map[string]string{"go.mod": "module example.org/app\n\nrequire example.org/lib v1.0.0\n", "main.go": "package main\nimport _ \"example.org/lib\"\n"}, []string{"module example.org/app\n\nrequire example.org/lib v1.1.0\n", "module example.org/app\n"}},
		{"pnpm", "packages/y/package.json", map[string]string{"pnpm-workspace.yaml": "packages:\n  - 'packages/*'\n", "packages/y/package.json": `{"name":"y"}`}, []string{`{"name":"y","version":"1.1.0"}`, "", `{"name":"y"}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeManifestTree(t, root, tc.initial, time.Time{})
			cfg := config.Default().Index
			cfg.Workers = 1
			idx, store := openManifestTestIndexer(t, root, "", cfg)
			for i, src := range tc.edits {
				file := filepath.Join(root, tc.path)
				if src == "" {
					require.NoError(t, os.Remove(file))
					delete(tc.initial, tc.path)
					idx.EvictFile(file)
				} else {
					tc.initial[tc.path] = src
					writeManifestTree(t, root, map[string]string{tc.path: src}, time.Now().Add(time.Duration(i+1)*time.Second))
					require.NoError(t, idx.IndexFile(file))
				}
				freshRoot := t.TempDir()
				writeManifestTree(t, freshRoot, tc.initial, time.Time{})
				_, fresh := openManifestTestIndexer(t, freshRoot, "", cfg)
				assertGraphMatchesFreshManifestState(t, store, fresh, tc.name)
				for _, e := range store.AllEdges() {
					if e.Kind == graph.EdgeDependsOnModule {
						require.NotNil(t, store.GetNode(e.To), "dangling target %s", e.To)
					}
				}
			}
		})
	}
}

func TestManifestSavePreservesServerLink(t *testing.T) {
	root := t.TempDir()
	const lock = `{"lockfileVersion":3,"packages":{"node_modules/react":{"version":"19.0.0"}}}`
	tree := map[string]string{
		".mcp.json":         `{"mcpServers":{"test":{"command":"npx","args":["react@19.0.0"]}}}`,
		"package-lock.json": lock,
		"package.json":      `{"name":"app"}`,
	}
	writeManifestTree(t, root, tree, time.Time{})
	cfg := config.Default().Index
	cfg.Workers = 1
	idx, db := openManifestTestIndexer(t, root, "repo", cfg)
	serverLink := "repo/mcp::server::.mcp.json::test -> repo/" + modules.ModuleNodeID("npm", "react", "19.0.0")
	require.Contains(t, collectGraphEdges(db, graph.EdgeDependsOnModule), serverLink)
	for i, edit := range []struct{ name, src string }{
		{"package.json", `{"name":"renamed"}`},
		{"package-lock.json", lock + "\n"},
		{"package-lock.json", strings.Replace(lock, "19.0.0", "20.0.0", 1)},
	} {
		writeManifestTree(t, root, map[string]string{edit.name: edit.src}, time.Now().Add(time.Duration(i+1)*time.Second))
		require.NoError(t, idx.IndexFile(filepath.Join(root, edit.name)))
		require.Contains(t, collectGraphEdges(db, graph.EdgeDependsOnModule), serverLink)
		require.NotNil(t, db.GetNode("repo/"+modules.ModuleNodeID("npm", "react", "19.0.0")))
	}
}

func TestManifestWarmAdditions(t *testing.T) {
	for _, tc := range []struct{ path, initial, extended string }{
		{"package.json", `{"name":"app","dependencies":{"a":"1"}}`, `{"name":"app","dependencies":{"a":"1","b":"2"}}`},
		{"package-lock.json", `{"lockfileVersion":3,"packages":{"node_modules/a":{"version":"1"}}}`, `{"lockfileVersion":3,"packages":{"node_modules/a":{"version":"1"},"node_modules/b":{"version":"2"}}}`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			root := t.TempDir()
			writeManifestTree(t, root, map[string]string{tc.path: tc.initial, "app.ts": "import b from 'b'\nexport const x=b\n"}, time.Time{})
			cfg := config.Default().Index
			cfg.Workers = 1
			idx, db := openManifestTestIndexer(t, root, "", cfg)
			for i, src := range []string{tc.initial + "\n", tc.extended, tc.extended, tc.initial} {
				writeManifestTree(t, root, map[string]string{tc.path: src}, time.Now().Add(time.Duration(i+1)*time.Second))
				require.NoError(t, idx.IndexFile(filepath.Join(root, tc.path)))
				want := []string{tc.path + " -> module::npm:a@1"}
				if src == tc.extended {
					want = append(want, tc.path+" -> module::npm:b@2", "app.ts::import::b -> module::npm:b@2")
					sort.Strings(want)
				}
				require.Equal(t, want, collectGraphEdges(db, graph.EdgeDependsOnModule))
			}
		})
	}
}

func TestManifestPnpmWarmEdits(t *testing.T) {
	const file = "pnpm-lock.yaml"
	const original = "lockfileVersion: '9.0'\npackages:\n  a@1:\n    resolution: {}\n"
	const extended = original + "  b@2:\n    resolution: {}\n"
	const updated = original + "  b@3:\n    resolution: {}\n"
	root := t.TempDir()
	writeManifestTree(t, root, map[string]string{
		file:                  original,
		"package.json":        `{"name":"app","dependencies":{"a":"^1"}}`,
		"pnpm-workspace.yaml": "packages:\n  - 'apps/*'\n",
		"apps/x/package.json": `{"name":"x"}`,
		"main.ts":             "import b from 'b/subpath'\nexport const x=b\n",
	}, time.Time{})
	cfg := config.Default().Index
	cfg.Workers = 1
	idx, db := openManifestTestIndexer(t, root, "", cfg)
	for i, src := range []string{original + "\n", extended, updated, updated, extended, extended + "  b@4:\n    resolution: {}\n", original, "", original} {
		if i == 3 {
			idx = New(db, manifestTestRegistry(), cfg, zap.NewNop())
			idx.SetRootPath(root)
		}
		abs := filepath.Join(root, file)
		if src == "" {
			require.NoError(t, os.Remove(abs))
			idx.EvictFile(abs)
		} else {
			writeManifestTree(t, root, map[string]string{file: src}, time.Now().Add(time.Duration(i+1)*time.Second))
			require.NoError(t, idx.IndexFile(abs))
		}
		_, fresh := openManifestTestIndexer(t, root, "", cfg)
		assertGraphMatchesFreshManifestState(t, db, fresh, src)
		if src == updated {
			require.Contains(t, collectGraphEdges(db, graph.EdgeDependsOnModule), "main.ts::import::b/subpath -> module::npm:b@3")
		}
	}
}

func TestManifestSearchAndImportRefresh(t *testing.T) {
	const file = "package.json"
	const initial = "{\n  \"description\": \"before\",\n  \"dependencies\": {\"a\":\"1\"}\n}"
	root := t.TempDir()
	writeManifestTree(t, root, map[string]string{file: initial, "main.ts": "import a from 'a'\nexport const x=a\n"}, time.Time{})
	cfg := config.Default().Index
	cfg.Workers = 1
	idx, db := openManifestTestIndexer(t, root, "", cfg)
	save := func(name, src string) {
		writeManifestTree(t, root, map[string]string{name: src}, time.Now().Add(time.Second))
		require.NoError(t, idx.IndexFile(filepath.Join(root, name)))
	}
	changed := strings.Replace(initial, "before", "after", 1)
	save(file, changed)
	require.Contains(t, db.GetNode(file+"::description").RetrievalMetadata().Signature, "after")
	save("main.ts", "import b from 'b'\nexport const x=b\n")
	save(file, strings.Replace(changed, `"a":"1"`, `"a":"1","b":"2"`, 1))
	require.Contains(t, collectGraphEdges(db, graph.EdgeDependsOnModule), "main.ts::import::b -> module::npm:b@2")
	_, fresh := openManifestTestIndexer(t, root, "", cfg)
	assertGraphMatchesFreshManifestState(t, db, fresh, "import changed after initial manifest scan")
}

func TestManifestPnpmReorderedProviders(t *testing.T) {
	a := modules.Spec{Path: "a", Version: "1", Ecosystem: "npm"}
	b := a
	b.Version = "2"
	old := &npmInput{specs: []modules.Spec{a, b}}
	next := &npmInput{specs: []modules.Spec{b, a, {Path: "c", Version: "1", Ecosystem: "npm"}}}
	require.False(t, (&Indexer{}).planNPMChange(old, next))
}

func TestManifestCargoWorkspaceSaveAndRestore(t *testing.T) {
	const manifest = "Cargo.toml"
	const member = "crates/a/Cargo.toml"
	const rootSrc = "[workspace]\nmembers = ['crates/*']\nexclude = ['crates/b']\n[dependencies]\nserde = '1'\n"
	const crate = "[package]\nname = 'a'\nversion = '0.1.0'\n"
	root := t.TempDir()
	writeManifestTree(t, root, map[string]string{
		manifest: rootSrc, member: crate,
		"crates/b/Cargo.toml": "[package]\nname = 'b'\n",
	}, time.Time{})
	cfg := config.Default().Index
	cfg.Workers = 1
	idx, db := openManifestTestIndexer(t, root, "", cfg)
	for i, edit := range []struct{ file, src string }{
		{manifest, rootSrc + "# comment\n"},
		{manifest, "\n" + rootSrc},
		{member, crate + "[dependencies]\nserde = '1'\n"},
		{"crates/b/Cargo.toml", "[package]\nname = 'b'\n[dependencies]\nanyhow = '1'\n"},
		{member, crate + "[lib]\nname = 'renamed'\n"},
		{manifest, strings.Replace(rootSrc, "'1'", "'2'", 1)},
		{manifest, strings.Replace(rootSrc, "crates/b", "crates/a", 1)},
		{manifest, rootSrc},
		{member, ""}, {member, crate},
		{manifest, ""}, {manifest, rootSrc},
	} {
		if i == 1 {
			idx = New(db, manifestTestRegistry(), cfg, zap.NewNop())
			idx.SetRootPath(root)
		}
		abs := filepath.Join(root, edit.file)
		if edit.src == "" {
			require.NoError(t, os.Remove(abs))
			idx.EvictFile(abs)
		} else {
			writeManifestTree(t, root, map[string]string{edit.file: edit.src}, time.Now().Add(time.Duration(i+1)*time.Second))
			require.NoError(t, idx.IndexFile(abs))
		}
		_, fresh := openManifestTestIndexer(t, root, "", cfg)
		assertGraphMatchesFreshManifestState(t, db, fresh, edit.file+" "+edit.src)
		if edit.src != "" {
			got, want := db.GetNode(edit.file), fresh.GetNode(edit.file)
			require.NotNil(t, got)
			require.Equal(t, want.EndLine, got.EndLine)
			require.Equal(t, want.Meta["cargo_library_name"], got.Meta["cargo_library_name"])
		}
	}
}

func TestManifestInertSaveRefreshesAcceptedSourceStamp(t *testing.T) {
	const name = "package.json"
	const owner = "fixture/package.json"
	const initial = `{"name":"app","scripts":{"build":"tsc"},"dependencies":{"lodash":"^4.0.0"}}`
	const scriptOnly = `{"name":"app","scripts":{"build":"tsc -b"},"dependencies":{"lodash":"^4.0.0"}}`
	const dependency = `{"name":"app","scripts":{"build":"tsc -b"},"dependencies":{"lodash":"^4.1.0"}}`
	f := newContractJobFixtureWithRegistry(t, map[string]string{name: initial, "main.ts": "import lodash from 'lodash'\nexport const x = lodash\n"}, manifestTestRegistry())
	assertSource := func(source string) {
		t.Helper()
		nodes := f.store.GetFileNodes(owner)
		stamp, ok := storedContractDependencyInputs(nodes)
		require.True(t, ok)
		require.Equal(t, contractInputHash([]byte(source)), stamp.Source)
		meta, err := f.store.FileMetasByPaths("fixture", []string{owner})
		require.NoError(t, err)
		require.Equal(t, contentHashForSource([]byte(source)), meta[owner].ContentHash)
		row, found, err := f.store.ContractBoundaryReceiptContext(t.Context(), "fixture", "", owner)
		require.NoError(t, err)
		require.True(t, found)
		require.True(t, row.Accepted)
		require.Equal(t, stamp.Source, row.SourceFingerprint)
		require.True(t, f.mi.indexers["fixture"].rawEdgesPriorCompleted(owner, nodes))
	}
	assertSource(initial)
	links := collectGraphEdges(f.store, graph.EdgeDependsOnModule)
	require.NotEmpty(t, links)
	scriptResult := rawEdgeProofSave(t, f, name, scriptOnly)
	require.Equal(t, 1, scriptResult.DerivedInvalidation.MetadataOnlyFiles, "script-only manifest save should stay on the metadata refresh path")
	assertSource(scriptOnly)
	require.Equal(t, links, collectGraphEdges(f.store, graph.EdgeDependsOnModule))
	rawEdgeProofSave(t, f, name, dependency)
	assertSource(dependency)
	require.NotEqual(t, links, collectGraphEdges(f.store, graph.EdgeDependsOnModule))
}
