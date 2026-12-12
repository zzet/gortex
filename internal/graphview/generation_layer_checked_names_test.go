package graphview

import (
	"sort"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// The checked name reads of a generation layer answer what the public reads
// answer, and report a failed read instead of answering it with misses.
func TestGenerationLayerCheckedNameReads(t *testing.T) {
	store := openStackStore(t, "checked_names")
	seedStackCorpus(t, store)
	commit := writeStackCommitGeneration(t, store)
	layer, err := NewGenerationLayer(store.AtGeneration(commit))
	if err != nil {
		t.Fatal(err)
	}
	names := stackProbeNames()
	checkedNames, err := layer.LayerNodesByNamesContext(t.Context(), names)
	if err != nil {
		t.Fatal(err)
	}
	assertSameStrings(t, "layer names", renderNodeMap(checkedNames), renderNodeMap(layer.LayerNodesByNames(names)))
	if len(checkedNames["New"]) != 1 || len(checkedNames["Fresh"]) != 1 {
		t.Fatalf("checked layer read lacks the generation's own symbols: %v", renderNodeMap(checkedNames))
	}
	for _, languages := range [][]string{nil, {"go"}, {"python"}} {
		checked, err := layer.LayerNodesByNamesInRepoLanguagesContext(t.Context(), names, stackRepo, languages)
		if err != nil {
			t.Fatal(err)
		}
		assertSameStrings(t, "layer repository names", renderNodeMap(checked),
			renderNodeMap(layer.LayerNodesByNamesInRepoLanguages(names, stackRepo, languages)))
	}

	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if got, err := layer.LayerNodesByNamesContext(t.Context(), names); err == nil {
		t.Fatalf("layer name read over a closed store returned %v and no error", renderNodeMap(got))
	}
	if got, err := layer.LayerNodesByNamesInRepoLanguagesContext(t.Context(), names, stackRepo, []string{"go"}); err == nil {
		t.Fatalf("layer repository name read over a closed store returned %v and no error", renderNodeMap(got))
	}
}

// A delta composing a layer whose read fails reports the failure even when
// the store at the bottom of its stack reads fine: the layer's rows are part
// of the answer, and the resolver would keep their absence as known-absent.
func TestDeltaNameScopesReportAFailedLayerRead(t *testing.T) {
	base := openStackStore(t, "base")
	seedStackCorpus(t, base)
	layerStore := openStackStore(t, "layer")
	seedStackCorpus(t, layerStore)
	commit := writeStackCommitGeneration(t, layerStore)
	layer, err := NewGenerationLayer(layerStore.AtGeneration(commit))
	if err != nil {
		t.Fatal(err)
	}
	scopes := []graph.ResolverNameScope{
		{RepoPrefix: stackRepo, Languages: []string{"", "go"}, Names: []string{"Fresh", "Keeper"}},
		{RepoPrefix: stackRepo, Names: []string{"Fresh"}},
		{AllRepos: true, Languages: []string{"", "go"}, Names: []string{"Fresh"}},
	}
	newDelta := func(cached bool) *graph.DeltaWriter {
		dw := graph.NewDeltaWriter(graph.NewOverlaidViewWithLayer(base.AtGeneration(0), layer), nil)
		if cached {
			dw.SetBaseProjectionCache(graph.NewBaseProjectionCache())
		}
		return dw
	}
	for _, cached := range []bool{false, true} {
		results, err := newDelta(cached).FindNodesByResolverNameScopes(scopes)
		if err != nil {
			t.Fatal(err)
		}
		for i := range scopes {
			if len(results[i]["Fresh"]) != 1 {
				t.Fatalf("cached=%v scope %d: the layer's Fresh is missing before the failure: %v", cached, i, results[i])
			}
		}
	}

	if err := layerStore.Close(); err != nil {
		t.Fatal(err)
	}
	for _, cached := range []bool{false, true} {
		for i, scope := range scopes {
			if got, err := newDelta(cached).FindNodesByResolverNameScopes([]graph.ResolverNameScope{scope}); err == nil {
				t.Fatalf("cached=%v scope %d: a failed layer read returned %v and no error", cached, i, got)
			}
		}
	}
}

func renderNodeMap(hits map[string][]*graph.Node) []string {
	var out []string
	for name, nodes := range hits {
		for _, line := range renderNodes(nodes) {
			out = append(out, name+" "+line)
		}
	}
	sort.Strings(out)
	return out
}
