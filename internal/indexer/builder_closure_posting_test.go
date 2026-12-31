//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"maps"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
)

// TestBuildCommitLayer_InterfacePostingBuiltOncePerBase builds layers over one
// base and over a chain of layers on it: each generation's interfaces are
// scanned once, and a write to the corpus makes the next walk scan it again.
func TestBuildCommitLayer_InterfacePostingBuiltOncePerBase(t *testing.T) {
	builderIsolateGit(t)
	dir := builderTempDir(t, "repo")
	builderGit(t, dir, "init", "--initial-branch=main")
	commit := func(tree map[string]string) (string, string) {
		builderWriteTree(t, dir, tree)
		builderGit(t, dir, "add", "-A")
		builderGit(t, dir, "commit", "-m", "step")
		return builderGit(t, dir, "rev-parse", "HEAD^{tree}"), builderGit(t, dir, "rev-parse", "HEAD")
	}
	with := func(tree map[string]string, path, body string) map[string]string {
		out := maps.Clone(tree)
		out[path] = body
		return out
	}
	impl := func(name string) string {
		return "package store\n\ntype " + name + " struct{}\n\n" +
			"func (v *" + name + ") Read(key string) string { return key }\n\n" +
			"func (v *" + name + ") Write(key string) {}\n"
	}

	files0 := map[string]string{
		"go.mod":        "module example.com/repro\n\ngo 1.22\n",
		"api/reader.go": "package api\n\ntype Reader interface {\n\tRead(key string) string\n}\n",
	}
	tree0, _ := commit(files0)
	store := builderOpenStore(t, "base")
	builderIndex(t, store, dir)
	builder := builderNewBuilder(store)

	// chain is the base a build over generations stands on.
	chain := func(generations ...int64) LayerBase {
		var reader graph.Reader = store.AtGeneration(0)
		var sources []graphview.GenerationSource
		for _, generation := range generations {
			handle := store.AtGeneration(generation)
			layer, err := graphview.NewGenerationLayer(handle)
			if err != nil {
				t.Fatalf("NewGenerationLayer(%d): %v", generation, err)
			}
			reader = graph.NewOverlaidViewWithLayer(reader, layer)
			sources = append(sources, graphview.GenerationSource{Generation: generation, Handle: handle, Layer: layer})
		}
		return commitLayerBase{Reader: reader, cloneSources: sources, cloneCorpusBase: store.AtGeneration(0)}
	}

	build := func(base LayerBase, baseTree string, files map[string]string, label string, carries ...string) (int64, string, int64) {
		t.Helper()
		targetTree, commitOID := commit(files)
		before := closurePostingScans.Load()
		generation, report, err := builder.BuildCommitLayer(context.Background(), CommitLayerRequest{
			Identity: GenerationIdentity{
				OwnerKind:           "dedicated_graph",
				GraphID:             "graph-posting",
				LayerID:             "layer-" + label,
				CheckoutID:          "checkout-posting",
				ProvenanceCommitOID: commitOID,
			},
			Base:          base,
			RepoDir:       dir,
			BaseTreeOID:   baseTree,
			TargetTreeOID: targetTree,
			RootPath:      dir,
			RepoPrefix:    builderRepoPrefix,
			WorkspaceID:   builderRepoPrefix,
			ProjectID:     builderRepoPrefix,
		})
		if err != nil {
			t.Fatalf("BuildCommitLayer %s: %v", label, err)
		}
		assertClosureCarries(t, report, carries...)
		return generation, targetTree, closurePostingScans.Load() - before
	}
	wantScans := func(label string, got, want int64) {
		t.Helper()
		if got != want {
			t.Fatalf("%s ran %d interface scans, want %d", label, got, want)
		}
	}

	_, _, scans := build(store, tree0, with(files0, "store/disk.go", impl("Disk")), "disk", "api/reader.go")
	wantScans("first layer over the base", scans, 1)
	_, _, scans = build(store, tree0, with(files0, "store/mem.go", impl("Mem")), "mem", "api/reader.go")
	wantScans("second layer over the same base", scans, 0)

	// A chain: the first link adds an interface, the next ones add types.
	files1 := with(files0, "api/writer.go", "package api\n\ntype Writer interface {\n\tWrite(key string)\n}\n")
	gen1, tree1, _ := build(store, tree0, files1, "writer")
	files2 := with(files1, "store/net.go", impl("Net"))
	gen2, tree2, scans := build(chain(gen1), tree1, files2, "net", "api/reader.go", "api/writer.go")
	wantScans("first build over the chain", scans, 1)
	_, _, scans = build(chain(gen1), tree1, with(files1, "store/tape.go", impl("Tape")), "tape", "api/reader.go", "api/writer.go")
	wantScans("second build over the same chain", scans, 0)
	files3 := with(files2, "store/ram.go", impl("Ram"))
	_, _, scans = build(chain(gen1, gen2), tree2, files3, "ram", "api/reader.go", "api/writer.go")
	wantScans("build over the grown chain", scans, 1)

	store.AddNode(&graph.Node{ID: "extra", Kind: graph.KindFunction, Name: "extra", FilePath: "extra.go"})
	_, _, scans = build(chain(gen1, gen2), tree2, with(files2, "store/rom.go", impl("Rom")), "rom", "api/reader.go", "api/writer.go")
	wantScans("build over a written corpus", scans, 1)
}
