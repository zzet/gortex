//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/resolver"
)

const (
	unexportedOption  = "package meta\n\ntype Point struct{}\n\ntype Option interface{ apply(Point) }\n"
	unexportedOwn     = "package meta\n\ntype Own struct{}\n\nfunc (Own) apply(Point) {}\n"
	unexportedForeign = "package other\n\ntype Foreign struct{}\n\nfunc (Foreign) apply(string) {}\n"
	unexportedLevel   = "package other\n\ntype Level int\n\nfunc (Level) apply(string) {}\n"
	unexportedEmbeds  = "package other\n\nimport \"example.com/m/meta\"\n\ntype Foreign struct{ meta.Own }\n\nfunc (Foreign) apply(string) {}\n"
)

func unexportedTree() map[string]string {
	return map[string]string{
		"app/go.mod":              "module example.com/m\n\ngo 1.22\n",
		"app/meta/option.go":      unexportedOption,
		"app/meta/own.go":         unexportedOwn,
		"app/meta/option_test.go": "package meta_test\n\ntype External struct{}\n\nfunc (External) apply(string) {}\n",
		"app/other/foreign.go":    unexportedForeign,
		"app/other/level.go":      unexportedLevel,
		"app/other/embeds.go":     "package other\n\nimport \"example.com/m/meta\"\n\ntype Embeds struct{ meta.Own }\n\nfunc (Embeds) apply(string) {}\n",
	}
}

func implementsAndOverrides(g graph.Reader) (rows []string) {
	for _, e := range g.AllEdges() {
		if e.Kind == graph.EdgeImplements || e.Kind == graph.EdgeOverrides {
			rows = append(rows, string(e.Kind)+" "+e.From+" "+e.To)
		}
	}
	slices.Sort(rows)
	return rows
}

// A Go type implements an interface with an unexported method only in the package of the
// interface, or by embedding a type of it. A save gives the links of a new index.
func TestUnexportedGoMethodLinksAfterASave(t *testing.T) {
	files := unexportedTree()
	w := newStartWorkspace(t, files)
	require.Equal(t, []string{
		"implements app/meta/own.go::Own app/meta/option.go::Option",
		"implements app/other/embeds.go::Embeds app/meta/option.go::Option",
	}, slices.DeleteFunc(implementsAndOverrides(w.store), func(row string) bool { return !strings.HasPrefix(row, "implements") }))

	for _, single := range []bool{false, true} {
		for i, step := range []map[string]string{
			{"app/other/foreign.go": unexportedForeign + "\n// saved\n"},
			{"app/other/foreign.go": unexportedEmbeds},
			{"app/other/foreign.go": unexportedForeign},
			{"app/meta/option.go": strings.ReplaceAll(unexportedOption, "apply", "Apply"), "app/other/foreign.go": strings.ReplaceAll(unexportedForeign, "apply", "Apply")},
			{"app/meta/option.go": unexportedOption},
			{"app/other/foreign.go": unexportedForeign},
			{"app/meta/option_test.go": "package meta\n\ntype External struct{}\n\nfunc (External) apply(string) {}\n"},
			{"app/meta/option_test.go": unexportedTree()["app/meta/option_test.go"]},
		} {
			var paths []string
			for _, name := range slices.Sorted(maps.Keys(step)) {
				files[name] = step[name]
				paths = append(paths, filepath.Join(w.repos[0].Path, strings.TrimPrefix(name, "app/")))
				bumpMtime(t, paths[len(paths)-1], step[name])
			}
			if single {
				for _, path := range paths {
					require.NoError(t, w.mi.GetIndexer("app").IndexFile(path))
				}
			} else {
				_, err := w.mi.IncrementalReindexRepo("app", paths)
				require.NoError(t, err)
			}
			require.Equal(t, implementsAndOverrides(newStartWorkspace(t, files).store), implementsAndOverrides(w.store), "single %v, save %d", single, i)
		}
	}
}

// An index of an older version loses the links that it guessed by the name alone.
func TestUpgradeDropsUnexportedGoMethodLinks(t *testing.T) {
	w := newStartWorkspace(t, unexportedTree())
	want := implementsAndOverrides(w.store)
	w.store.AddBatch(nil, []*graph.Edge{
		{From: "app/other/foreign.go::Foreign", To: "app/meta/option.go::Option", Kind: graph.EdgeImplements,
			FilePath: "app/other/foreign.go", Line: 3, Meta: map[string]any{"via": resolver.MetaViaMethodSetInference}},
	})
	require.NotEqual(t, want, implementsAndOverrides(w.store))
	w.startAgain(func() {
		store := w.store.(*store_sqlite.Store)
		state, found, err := store.GetRepoIndexState("app")
		require.NoError(t, err)
		require.True(t, found)
		older := extractorVersionsSnapshot()
		older["go"]--
		state.ExtractorVersions = snapshotJSON(t, older)
		require.NoError(t, store.SetRepoIndexState(state))
	}, nil)
	require.Equal(t, want, implementsAndOverrides(w.store))
}

// A linked worktree reads its commit as a layer over the index of the main checkout.
func TestBuildCommitLayer_UnexportedGoMethod(t *testing.T) {
	tree := func(foreign, option string) map[string]string {
		out := make(map[string]string)
		for name, text := range unexportedTree() {
			out[strings.TrimPrefix(name, "app/")] = text
		}
		out["other/foreign.go"], out["meta/option.go"] = foreign, option
		return out
	}
	plain := "package meta\n\ntype Point struct{}\n"
	for name, trees := range map[string][2]map[string]string{
		"interface added": {tree(unexportedForeign, plain), tree(unexportedForeign, unexportedOption)},
		"type added":      {tree("package other\n", unexportedOption), tree(unexportedForeign, unexportedOption)},
		"body edited":     {tree(unexportedForeign, unexportedOption), tree(unexportedForeign+"\n// edited\n", unexportedOption)},
		"embeds now":      {tree(unexportedForeign, unexportedOption), tree(unexportedEmbeds, unexportedOption)},
		"embeds no more":  {tree(unexportedEmbeds, unexportedOption), tree(unexportedForeign, unexportedOption)},
	} {
		t.Run(name, func(t *testing.T) {
			c := buildClosureCase(t, trees[0], trees[1])
			builderAssertReadersAgree(t, c.composed, c.flat)
		})
	}
}

// Saves in a linked worktree, which write a layer over the shared index.
func TestWorktreeSaveKeepsUnexportedGoMethodLinks(t *testing.T) {
	files := make(map[string]string)
	for name, text := range unexportedTree() {
		files[strings.TrimPrefix(name, "app/")] = text
	}
	f, _, l := mcpChainFixture(t, files, false)
	for i, step := range []struct{ path, text string }{
		{"other/foreign.go", unexportedForeign + "\n// saved\n"},
		{"other/foreign.go", unexportedEmbeds},
		{"other/foreign.go", unexportedForeign},
		{"meta/option.go", unexportedOption + "\n// saved\n"},
		{"meta/option.go", strings.ReplaceAll(unexportedOption, "apply", "Apply")},
		{"meta/option.go", unexportedOption},
	} {
		mcpEdit(t, l, f, func() { builderWriteFile(t, f.worktree, step.path, step.text) })
		view := chainMaterialize(t, f)
		flat := builderOpenStore(t, "flat")
		builderIndex(t, flat, f.worktree)
		require.Equal(t, implementsAndOverrides(flat), implementsAndOverrides(view.Reader), "save %d", i)
		view.Close()
	}
}
