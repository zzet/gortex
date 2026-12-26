//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

// fieldLinksBaseTree is a repository with two same-named fields in p:
// FeedEntryProperties.ID and Other.ID. Only the first type is named by the
// changed use.go, so the sparse layer carries p/feed.go as context and leaves
// p/other.go in the layer below. Unk's `y.ID` has no receiver type, so Pass 4
// must count both fields in p or admit ambiguity that a clean index sees.
func fieldLinksBaseTree() map[string]string {
	return map[string]string{
		"go.mod":     "module example.com/f\n\ngo 1.22\n",
		"m/issue.go": "package m\n\ntype Issue struct {\n\tID int\n\tTitle string\n}\n\nfunc Load() *Issue { return &Issue{} }\n",
		"p/feed.go":  "package p\n\ntype FeedEntryProperties struct {\n\tID string\n}\n",
		"p/other.go": "package p\n\ntype Other struct {\n\tID string\n}\n",
		"p/use.go":   "package p\n\nimport \"example.com/f/m\"\n\nfunc Use() int {\n\tissue := m.Load()\n\treturn issue.ID\n}\n\nfunc Feed(f FeedEntryProperties) string { return f.ID }\n\nfunc Unk(x any) int {\n\ty := pick(x)\n\treturn y.ID\n}\n",
		"p/mk.go":    "package p\n\nfunc Make() *FeedEntryProperties { return &FeedEntryProperties{ID: \"a\"} }\n",
		"z/z.go":     "package z\n\nfunc Z() int { return 1 }\n",
	}
}

// fieldLinksEdit rewrites one file in tree with old -> new, failing when old
// is absent so a typo in the fixture cannot silently make a subtest vacuous.
func fieldLinksEdit(t *testing.T, tree map[string]string, path, old, new string) {
	t.Helper()
	if old != "" {
		if !strings.Contains(tree[path], old) {
			t.Fatalf("fixture %s does not contain %q", path, old)
		}
		tree[path] = strings.Replace(tree[path], old, new, 1)
		return
	}
	if new == "" {
		delete(tree, path)
		return
	}
	tree[path] = new
}

type fieldLinksRepo struct {
	t        *testing.T
	dir      string
	tree     map[string]string
	prevTree string
}

func newFieldLinksRepo(t *testing.T, tree map[string]string) *fieldLinksRepo {
	t.Helper()
	dir := builderTempDir(t, "field-links-repo")
	builderGit(t, dir, "init", "--initial-branch=main")
	repo := &fieldLinksRepo{t: t, dir: dir, tree: tree}
	repo.prevTree = repo.commit()
	return repo
}

func (r *fieldLinksRepo) commit() string {
	r.t.Helper()
	builderWriteTree(r.t, r.dir, r.tree)
	builderGit(r.t, r.dir, "add", "-A")
	builderGit(r.t, r.dir, "commit", "-q", "-m", "c")
	return builderGit(r.t, r.dir, "rev-parse", "HEAD^{tree}")
}

func fieldLinksBuildLayer(
	t *testing.T,
	store *store_sqlite.Store,
	repoDir string,
	view graph.Reader,
	layerID, baseTree, targetTree string,
) (int64, graph.Reader) {
	t.Helper()
	generationID, _, err := builderNewBuilder(store).BuildCommitLayer(context.Background(), CommitLayerRequest{
		Identity: GenerationIdentity{
			OwnerKind: "dedicated_graph", GraphID: "graph-fixture",
			LayerID: layerID, CheckoutID: "checkout-fixture",
		},
		Base:        commitLayerBase{Reader: view},
		RepoDir:     repoDir,
		BaseTreeOID: baseTree, TargetTreeOID: targetTree,
		RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
	})
	if err != nil {
		t.Fatalf("BuildCommitLayer(%s): %v", layerID, err)
	}
	layer, err := graphview.NewGenerationLayer(store.AtGeneration(generationID))
	if err != nil {
		t.Fatalf("NewGenerationLayer(%d): %v", generationID, err)
	}
	return generationID, graph.NewOverlaidViewWithLayer(view, layer)
}

// TestCommitLayerFieldFallbackMatchesCleanIndex covers the same-directory
// field fallback across a sparse layer: the composed view must agree with a
// clean index of the same tree, not link a same-named field that only the
// layer's context happened to carry.
func TestCommitLayerFieldFallbackMatchesCleanIndex(t *testing.T) {
	builderIsolateGit(t)

	for _, tc := range []struct {
		name  string
		base  func() map[string]string
		edits []func(t *testing.T, tree map[string]string)
	}{
		{
			name: "two same-named fields one in context",
			base: fieldLinksBaseTree,
			edits: []func(*testing.T, map[string]string){
				func(t *testing.T, tree map[string]string) {
					fieldLinksEdit(t, tree, "p/use.go", "issue.ID\n", "issue.ID + 1\n")
				},
			},
		},
		{
			name: "second field in changed file stays ambiguous",
			base: fieldLinksBaseTree,
			edits: []func(*testing.T, map[string]string){
				func(t *testing.T, tree map[string]string) {
					fieldLinksEdit(t, tree, "p/use.go", "issue.ID\n", "issue.ID + 1\n")
					fieldLinksEdit(t, tree, "p/other.go", "ID string\n", "ID string\n\tExtra int\n")
				},
			},
		},
		{
			name: "second field removed from changed file leaves one",
			base: fieldLinksBaseTree,
			edits: []func(*testing.T, map[string]string){
				func(t *testing.T, tree map[string]string) {
					fieldLinksEdit(t, tree, "p/use.go", "issue.ID\n", "issue.ID + 1\n")
					fieldLinksEdit(t, tree, "p/other.go", "ID string\n", "Extra string\n")
				},
			},
		},
		{
			name: "deleted second field leaves one",
			base: fieldLinksBaseTree,
			edits: []func(*testing.T, map[string]string){
				func(t *testing.T, tree map[string]string) {
					fieldLinksEdit(t, tree, "p/use.go", "issue.ID\n", "issue.ID + 1\n")
					fieldLinksEdit(t, tree, "p/other.go", "", "")
				},
			},
		},
		{
			name: "renamed-away second field leaves one",
			base: fieldLinksBaseTree,
			edits: []func(*testing.T, map[string]string){
				func(t *testing.T, tree map[string]string) {
					fieldLinksEdit(t, tree, "p/use.go", "issue.ID\n", "issue.ID + 1\n")
					other := tree["p/other.go"]
					delete(tree, "p/other.go")
					tree["q/other.go"] = strings.Replace(other, "package p", "package q", 1)
				},
			},
		},
		{
			name: "folder really has one such field",
			base: func() map[string]string {
				tree := fieldLinksBaseTree()
				delete(tree, "p/other.go")
				return tree
			},
			edits: []func(*testing.T, map[string]string){
				func(t *testing.T, tree map[string]string) {
					fieldLinksEdit(t, tree, "p/use.go", "issue.ID\n", "issue.ID + 1\n")
				},
			},
		},
		{
			name: "only field below reached through base-bound read",
			base: func() map[string]string {
				tree := fieldLinksBaseTree()
				delete(tree, "p/other.go")
				return tree
			},
			edits: []func(*testing.T, map[string]string){
				func(t *testing.T, tree map[string]string) {
					fieldLinksEdit(t, tree, "p/use.go", "issue.ID\n", "issue.ID + 1\n")
					fieldLinksEdit(t, tree, "p/use.go",
						"func Feed(f FeedEntryProperties) string { return f.ID }",
						"func Feed(f any) string { return f.ID }")
				},
			},
		},
		{
			name: "two commit layers over the base",
			base: fieldLinksBaseTree,
			edits: []func(*testing.T, map[string]string){
				func(t *testing.T, tree map[string]string) {
					fieldLinksEdit(t, tree, "p/use.go", "issue.ID\n", "issue.ID + 1\n")
				},
				func(t *testing.T, tree map[string]string) {
					fieldLinksEdit(t, tree, "p/use.go", "issue.ID + 1\n", "issue.ID + 2\n")
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newFieldLinksRepo(t, tc.base())
			store := builderOpenStore(t, "base")
			// The base index is a clean index of the base tree.
			baseDir := builderTempDir(t, "base-index")
			builderWriteTree(t, baseDir, repo.tree)
			builderIndex(t, store, baseDir)
			view := graph.Reader(store.AtGeneration(0))

			baseTree := repo.prevTree
			for i, edit := range tc.edits {
				edit(t, repo.tree)
				targetTree := repo.commit()
				_, view = fieldLinksBuildLayer(t, store, repo.dir, view,
					fmt.Sprintf("layer-%d-%s", i, targetTree), baseTree, targetTree)
				baseTree = targetTree
			}

			cleanDir := builderTempDir(t, "clean")
			builderWriteTree(t, cleanDir, repo.tree)
			clean := builderOpenStore(t, "clean")
			builderIndex(t, clean, cleanDir)

			builderAssertReadersAgree(t, view, clean)
		})
	}
}

func fieldLinksReadEdge(t *testing.T, reader graph.Reader, fromSuffix string) *graph.Edge {
	t.Helper()
	for _, edge := range reader.AllEdges() {
		if edge != nil && edge.Kind == graph.EdgeReads && strings.HasSuffix(edge.From, fromSuffix) {
			return edge
		}
	}
	t.Fatalf("no EdgeReads edge from %s", fromSuffix)
	return nil
}

// fieldLinksKnownLayerView builds one sparse layer over base and returns the
// layered view and a clean index of the target tree.
func fieldLinksKnownLayerView(
	t *testing.T,
	base func() map[string]string,
	edit func(t *testing.T, tree map[string]string),
) (graph.Reader, graph.Reader) {
	t.Helper()
	repo := newFieldLinksRepo(t, base())
	baseStore := builderOpenStore(t, "base")
	baseDir := builderTempDir(t, "base-index")
	builderWriteTree(t, baseDir, repo.tree)
	builderIndex(t, baseStore, baseDir)
	view := graph.Reader(baseStore.AtGeneration(0))
	baseTree := repo.prevTree
	edit(t, repo.tree)
	targetTree := repo.commit()
	_, view = fieldLinksBuildLayer(t, baseStore, repo.dir, view,
		"layer-"+targetTree, baseTree, targetTree)
	cleanDir := builderTempDir(t, "clean")
	builderWriteTree(t, cleanDir, repo.tree)
	clean := builderOpenStore(t, "clean")
	builderIndex(t, clean, cleanDir)
	return view, clean
}

// TestCommitLayerKnownFieldFallbackGaps pins the layer/clean divergences that
// already exist on main around the same-directory field fallback. They are not
// caused by the below-layer count; update these expectations when closure or
// incremental edges cover them.
func TestCommitLayerKnownFieldFallbackGaps(t *testing.T) {
	builderIsolateGit(t)

	t.Run("only field sits in a file the layer does not read", func(t *testing.T) {
		base := fieldLinksBaseTree()
		base["p/use.go"] = "package p\n\nimport \"example.com/f/m\"\n\nfunc Use() int {\n\tissue := m.Load()\n\treturn issue.ID\n}\n\nfunc Unk(x any) int {\n\ty := pick(x)\n\treturn y.ID\n}\n"
		view, clean := fieldLinksKnownLayerView(t, func() map[string]string { return base }, func(t *testing.T, tree map[string]string) {
			fieldLinksEdit(t, tree, "p/other.go", "", "")
			fieldLinksEdit(t, tree, "p/use.go", "package p\n", "package p\n\n// touched\n")
		})
		cleanEdge := fieldLinksReadEdge(t, clean, "p/use.go::Use")
		layerEdge := fieldLinksReadEdge(t, view, "p/use.go::Use")
		if graph.IsUnresolvedTarget(cleanEdge.To) || !strings.Contains(cleanEdge.To, "p/feed.go") {
			t.Fatalf("clean read target = %q, want p/feed.go field", cleanEdge.To)
		}
		if !graph.IsUnresolvedTarget(layerEdge.To) {
			t.Fatalf("layer read target = %q, want unresolved known gap", layerEdge.To)
		}
	})

	t.Run("second field added while reading file stays unchanged", func(t *testing.T) {
		base := fieldLinksBaseTree()
		delete(base, "p/other.go")
		view, clean := fieldLinksKnownLayerView(t, func() map[string]string { return base }, func(t *testing.T, tree map[string]string) {
			fieldLinksEdit(t, tree, "p/other.go", "",
				"package p\n\ntype Other struct {\n\tID string\n}\n")
		})
		cleanEdge := fieldLinksReadEdge(t, clean, "p/use.go::Use")
		layerEdge := fieldLinksReadEdge(t, view, "p/use.go::Use")
		if !graph.IsUnresolvedTarget(cleanEdge.To) {
			t.Fatalf("clean read target = %q, want unresolved", cleanEdge.To)
		}
		if graph.IsUnresolvedTarget(layerEdge.To) || !strings.Contains(layerEdge.To, "p/feed.go") {
			t.Fatalf("layer read target = %q, want p/feed.go field known gap", layerEdge.To)
		}
	})
}
