//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sort"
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

// TestSaveManifestPreservesDependenciesAndWorkspaceLinks verifies that saving
// a root or workspace-member manifest preserves its module nodes,
// EdgeDependsOnModule links, and EdgePackageWorkspaceMember links to match a
// fresh index of the same files (issue #3540).
func TestSaveManifestPreservesDependenciesAndWorkspaceLinks(t *testing.T) {
	type step struct {
		name               string
		edits              map[string]string
		wantDependsOn      []string // sorted "from -> to" EdgeDependsOnModule edges
		wantWorkspaceLinks []string // sorted "from -> to" EdgePackageWorkspaceMember edges
	}

	ecosystems := []struct {
		name    string
		initial map[string]string
		steps   []step
	}{
		{
			name: "npm",
			initial: map[string]string{
				"package.json": `{
  "name": "root",
  "private": true,
  "workspaces": ["packages/*"],
  "dependencies": { "react": "19.0.0" },
  "devDependencies": { "mocha": "10.0.0" }
}`,
				"packages/a/package.json": `{"name":"a","version":"1.0.0"}`,
				"packages/b/package.json": `{"name":"b","version":"1.0.0"}`,
			},
			steps: []step{
				{
					name: "save workspace member manifest",
					edits: map[string]string{
						"packages/a/package.json": "{\n  \"name\": \"a\",\n  \"version\": \"1.0.1\"\n}\n",
					},
					wantDependsOn: []string{
						"repo/package.json -> repo/" + modules.ModuleNodeID("npm", "mocha", "10.0.0"),
						"repo/package.json -> repo/" + modules.ModuleNodeID("npm", "react", "19.0.0"),
					},
					wantWorkspaceLinks: []string{
						"repo/" + modules.WorkspaceRootNodeID(modules.WorkspaceNPM, ".") + " -> repo/packages/a/package.json",
						"repo/" + modules.WorkspaceRootNodeID(modules.WorkspaceNPM, ".") + " -> repo/packages/b/package.json",
					},
				},
				{
					name: "save root manifest",
					edits: map[string]string{
						"package.json": `{
  "name": "root",
  "private": true,
  "workspaces": ["packages/*"],
  "dependencies": { "react": "19.0.0" },
  "devDependencies": { "mocha": "10.10.0" }
}`,
					},
					wantDependsOn: []string{
						"repo/package.json -> repo/" + modules.ModuleNodeID("npm", "mocha", "10.10.0"),
						"repo/package.json -> repo/" + modules.ModuleNodeID("npm", "react", "19.0.0"),
					},
					wantWorkspaceLinks: []string{
						"repo/" + modules.WorkspaceRootNodeID(modules.WorkspaceNPM, ".") + " -> repo/packages/a/package.json",
						"repo/" + modules.WorkspaceRootNodeID(modules.WorkspaceNPM, ".") + " -> repo/packages/b/package.json",
					},
				},
			},
		},
		{
			name: "cargo",
			initial: map[string]string{
				"Cargo.toml": `[workspace]
members = ["crates/*"]

[dependencies]
serde = "1.0.0"
`,
				"crates/a/Cargo.toml": `[package]
name = "a"
version = "0.1.0"
`,
				"crates/b/Cargo.toml": `[package]
name = "b"
version = "0.1.0"
`,
			},
			steps: []step{
				{
					name: "save workspace member manifest",
					edits: map[string]string{
						"crates/a/Cargo.toml": `[package]
name = "a"
version = "0.1.10"
`,
					},
					wantDependsOn: []string{
						"repo/Cargo.toml -> repo/" + modules.ModuleNodeID("cargo", "serde", "1.0.0"),
					},
					wantWorkspaceLinks: []string{
						"repo/" + modules.WorkspaceRootNodeID(modules.WorkspaceCargo, ".") + " -> repo/crates/a/Cargo.toml",
						"repo/" + modules.WorkspaceRootNodeID(modules.WorkspaceCargo, ".") + " -> repo/crates/b/Cargo.toml",
					},
				},
				{
					name: "save root manifest",
					edits: map[string]string{
						"Cargo.toml": `[workspace]
members = ["crates/*"]

[dependencies]
serde = "1.0.200"
`,
					},
					wantDependsOn: []string{
						"repo/Cargo.toml -> repo/" + modules.ModuleNodeID("cargo", "serde", "1.0.200"),
					},
					wantWorkspaceLinks: []string{
						"repo/" + modules.WorkspaceRootNodeID(modules.WorkspaceCargo, ".") + " -> repo/crates/a/Cargo.toml",
						"repo/" + modules.WorkspaceRootNodeID(modules.WorkspaceCargo, ".") + " -> repo/crates/b/Cargo.toml",
					},
				},
			},
		},
	}

	writeTree := func(root string, files map[string]string, bump time.Time) {
		for rel, content := range files {
			abs := filepath.Join(root, filepath.FromSlash(rel))
			require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0o755))
			require.NoError(t, os.WriteFile(abs, []byte(content), 0o644))
			if !bump.IsZero() {
				require.NoError(t, os.Chtimes(abs, bump, bump))
			}
		}
	}

	openRepo := func(root, saveKind string) (graph.Store, func(...string)) {
		store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		reg := parser.NewRegistry()
		languages.RegisterAll(reg)

		if saveKind == "file" {
			cfg := config.Default().Index
			cfg.Workers = 1
			idx := New(store, reg, cfg, zap.NewNop())
			idx.SetRepoPrefix("repo")
			_, err := idx.Index(root)
			require.NoError(t, err)
			return store, func(paths ...string) {
				for _, p := range paths {
					require.NoError(t, idx.IndexFile(p))
				}
			}
		}

		cfg := &config.GlobalConfig{Repos: []config.RepoEntry{{Name: "repo", Path: root}}}
		cfg.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
		require.NoError(t, cfg.Save())
		cm, err := config.NewConfigManager(cfg.ConfigPath())
		require.NoError(t, err)
		mi := NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop())
		t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
		_, err = mi.IndexAll()
		require.NoError(t, err)
		return store, func(paths ...string) {
			_, err := mi.IncrementalReindexRepo("repo", paths)
			require.NoError(t, err)
		}
	}

	for _, eco := range ecosystems {
		for _, saveKind := range []string{"file", "repo"} {
			t.Run(eco.name+"/"+saveKind, func(t *testing.T) {
				tree := make(map[string]string, len(eco.initial))
				for k, v := range eco.initial {
					tree[k] = v
				}
				root := t.TempDir()
				writeTree(root, tree, time.Time{})
				store, save := openRepo(root, saveKind)

				mtime := time.Now().Add(2 * time.Second)
				for _, st := range eco.steps {
					var editedPaths []string
					for rel, body := range st.edits {
						tree[rel] = body
						editedPaths = append(editedPaths, filepath.Join(root, filepath.FromSlash(rel)))
					}
					sort.Strings(editedPaths)
					writeTree(root, st.edits, mtime)
					mtime = mtime.Add(2 * time.Second)
					save(editedPaths...)

					freshRoot := t.TempDir()
					writeTree(freshRoot, tree, time.Time{})
					freshStore, _ := openRepo(freshRoot, saveKind)

					require.Equal(t, st.wantDependsOn, collectGraphEdges(freshStore, graph.EdgeDependsOnModule), "%s: fresh depends_on_module", st.name)
					require.Equal(t, st.wantWorkspaceLinks, collectGraphEdges(freshStore, graph.EdgePackageWorkspaceMember), "%s: fresh package_workspace_member", st.name)

					assert.Equal(t, collectGraphEdges(freshStore, graph.EdgeDependsOnModule), collectGraphEdges(store, graph.EdgeDependsOnModule), "%s: saved depends_on_module", st.name)
					assert.Equal(t, collectGraphNodes(freshStore, graph.KindModule), collectGraphNodes(store, graph.KindModule), "%s: saved module nodes", st.name)
					assert.Equal(t, collectGraphEdges(freshStore, graph.EdgePackageWorkspaceMember), collectGraphEdges(store, graph.EdgePackageWorkspaceMember), "%s: saved package_workspace_member", st.name)
					assert.Equal(t, collectWorkspaceRootIDs(freshStore), collectWorkspaceRootIDs(store), "%s: saved workspace root nodes", st.name)
				}
			})
		}
	}
}

func collectGraphEdges(r graph.Reader, kind graph.EdgeKind) []string {
	var out []string
	for _, e := range r.AllEdges() {
		if e.Kind == kind {
			out = append(out, e.From+" -> "+e.To)
		}
	}
	sort.Strings(out)
	return out
}

func collectGraphNodes(r graph.Reader, kind graph.NodeKind) []string {
	var out []string
	for _, n := range r.AllNodes() {
		if n.Kind == kind {
			out = append(out, n.ID)
		}
	}
	sort.Strings(out)
	return out
}

func collectWorkspaceRootIDs(r graph.Reader) []string {
	var out []string
	for _, n := range r.AllNodes() {
		if n.Kind == graph.KindPackage {
			if isWS, _ := n.Meta["package_workspace"].(bool); isWS {
				out = append(out, n.ID)
			}
		}
	}
	slices.Sort(out)
	return out
}
