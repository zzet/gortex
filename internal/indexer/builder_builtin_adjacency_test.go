//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/semantic"
)

// sharedSourceTree is four packages with nothing in common but the shared
// names they use: the builtins append, len and string, and package strings.
// The bodies are too different to be clone partners, so a change to one
// package leaves the other files out of the layer. min has one user, b.go.
func sharedSourceTree() map[string]string {
	return map[string]string{
		"go.mod": "module example.com/fixture\n\ngo 1.22\n",
		"a/a.go": `package a

import "strings"

func A(in []string, raw []byte) (string, int) {
	in = append(in, string(raw))
	n := len(in)
	out := strings.ToUpper(in[0])
	return out, n
}
`,
		"b/b.go": `package b

import "strings"

type B struct{ rows []int }

func (b *B) Grow(raw []rune) string {
	for i := 0; i < 3; i++ {
		b.rows = append(b.rows, i)
	}
	size := len(b.rows)
	if size > 7 {
		return string(raw)
	}
	least := min(size, 4)
	_ = least
	low := strings.ToLower("B")
	return low
}
`,
		"u/u.go": `package u

import "strings"

var seen []string

func U(raw []byte) string {
	text := string(raw)
	seen = append(seen, text)
	switch count := len(seen); count {
	case 1:
		seen = nil
	}
	return strings.ToUpper(text)
}
`,
		"v/v.go": `package v

import "strings"

func V(words map[string]bool) (last string) {
	keys := []string{}
	for word := range words {
		last = strings.TrimSpace(word)
		keys = append(keys, last)
	}
	total := len(keys) * 2
	_ = total
	return last
}
`,
	}
}

// TestCommitLayersKeepOtherFilesEdgesOutOfSharedSources builds two commit
// layers over a base, each changing one file, and compares every read of the
// composed view with a new index of the same tree. The outgoing edges of
// append, of len and of a library symbol are recorded in the files that use
// them, and a layer that claims the whole node hides the ones of the files it
// never touched. With the type checker, the external symbols of one package
// (`ext::go:strings::…`) also record their module edges at one shared path,
// and a layer that claims this path hides the ones of the symbols it does not
// carry.
//
// The first commit also adds the first use of a builtin (cap) and of an
// external symbol (strings.Repeat); the second removes the last use of min.
func TestCommitLayersKeepOtherFilesEdgesOutOfSharedSources(t *testing.T) {
	commits := []struct {
		file string
		edit *strings.Replacer
	}{
		{"a/a.go", strings.NewReplacer("n := len(in)\n", "n := len(in) + 1\n\troom := cap(in)\n\t_ = room\n\tlong := strings.Repeat(in[0], n)\n\t_ = long\n")},
		{"b/b.go", strings.NewReplacer("\tleast := min(size, 4)\n\t_ = least\n", "")},
	}
	builtin := builderRepoPrefix + "::builtin::go::"
	// The sources, and a path the layers must leave alone that records an
	// edge out of each.
	shared := map[string]string{
		builtin + "append":       builderRepoPrefix + "/u/u.go",
		builtin + "len":          builderRepoPrefix + "/u/u.go",
		builtin + "type::string": builderRepoPrefix + "/u/u.go",
		builderRepoPrefix + "::stdlib::strings::ToUpper": builderRepoPrefix + "/u/u.go",
	}
	for _, mode := range []struct {
		name          string
		typed, onDisk bool
	}{
		{"names only", false, false},
		{"type checker", true, false},
		{"type checker, payload withdrawn on disk", true, true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			builderIsolateGit(t)
			if mode.onDisk {
				forceContextWithdrawalFallback(t)
			}
			index := builderIndex
			sources := maps.Clone(shared)
			var manager *semantic.Manager
			if mode.typed {
				t.Setenv("GORTEX_ENRICH_MIN_NODES", "1")
				manager = goTypesManager(t)
				index = builderIndexSemantic(manager)
				sources["ext::go:strings::TrimSpace"] = "external::go:strings"
			}
			dir := builderTempDir(t, "repo")
			builderGit(t, dir, "init", "--initial-branch=main")
			tree := sharedSourceTree()
			commit := func() string {
				builderWriteTree(t, dir, tree)
				builderGit(t, dir, "add", "-A")
				builderGit(t, dir, "commit", "-q", "-m", "commit")
				return builderGit(t, dir, "rev-parse", "HEAD^{tree}")
			}
			previous := commit()
			store := builderOpenStore(t, "base")
			index(t, store, dir)
			var view graph.Reader = store.AtGeneration(0)
			if view.GetNode(builtin+"min") == nil || view.GetNode(builtin+"cap") != nil {
				t.Fatal("the base must use min and not cap")
			}

			for i, change := range commits {
				tree[change.file] = change.edit.Replace(tree[change.file])
				target := commit()
				builder := builderNewBuilder(store)
				builder.Semantic = manager
				generationID, report, err := builder.BuildCommitLayer(context.Background(), CommitLayerRequest{
					Identity: GenerationIdentity{
						OwnerKind: "dedicated_graph", GraphID: "graph-fixture",
						LayerID: "layer-" + target, CheckoutID: "checkout-fixture",
						ProvenanceCommitOID: builderGit(t, dir, "rev-parse", "HEAD"),
					},
					Base:          commitLayerBase{Reader: view},
					RepoDir:       dir,
					BaseTreeOID:   previous,
					TargetTreeOID: target,
					RepoPrefix:    builderRepoPrefix,
					WorkspaceID:   builderRepoPrefix,
					ProjectID:     builderRepoPrefix,
				})
				if err != nil {
					t.Fatalf("BuildCommitLayer %d: %v", i+1, err)
				}
				if report.ContextHeldInMemory == mode.onDisk {
					t.Fatalf("layer %d: context held in memory = %t", i+1, report.ContextHeldInMemory)
				}
				if !slices.Equal(report.IndexedPaths, []string{change.file, "go.mod"}) {
					t.Fatalf("layer %d indexed %v; the other files must stay untouched", i+1, report.IndexedPaths)
				}
				propAssertRedundantPathlessPruned(t, store, generationID, view)
				layer, err := graphview.NewGenerationLayer(store.AtGeneration(generationID))
				if err != nil {
					t.Fatalf("NewGenerationLayer: %v", err)
				}
				view = graph.NewOverlaidViewWithLayer(view, layer)
				previous = target

				clean := builderOpenStore(t, fmt.Sprintf("clean-%d", i+1))
				index(t, clean, dir)
				for id, path := range sources {
					want := clean.GetOutEdges(id)
					if !slices.ContainsFunc(want, func(e *graph.Edge) bool { return e.FilePath == path }) {
						t.Errorf("a new index has no edge out of %s at %s; the case tests nothing", id, path)
					}
					builderSameStrings(t, fmt.Sprintf("layer %d: edges out of %s", i+1, id),
						builderRenderEdges(view.GetOutEdges(id)), builderRenderEdges(want))
				}
				builderAssertReadersAgree(t, view, clean.AtGeneration(0))
			}
			if view.GetNode(builtin+"cap") == nil || view.GetNode(builtin+"min") != nil {
				t.Error("the view must have cap, which a layer added, and not min, whose last use a layer removed")
			}
		})
	}
}
