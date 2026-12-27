package resolver

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// A full pass looks a component up by the name its import path ends with, for
// two files. In between, another writer moves the component.
func TestFullPassForgetsNamesAfterAnInterleavedEdit(t *testing.T) {
	t.Setenv("GORTEX_RESOLVE_CHUNK", "1")
	t.Setenv("GORTEX_RESOLVE_CHUNK_SIZE", "1")
	page := "<script setup>\nimport Panel from '@/shop/Widget.vue'\n</script>\n<template><Panel /></template>"
	source := buildGraphFromSources(t, map[string]string{
		"First.vue":       page,
		"Late.vue":        page,
		"shop/Widget.vue": `<template><div /></template>`,
	})
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close()) }()
	store.AddBatch(source.AllNodes(), source.AllEdges())
	targets := func() (resolved []string) {
		for _, id := range []string{"First.vue::First", "Late.vue::Late"} {
			for _, e := range store.GetOutEdges(id) {
				if e.Meta["template"] == true && !graph.IsUnresolvedTarget(e.To) {
					resolved = append(resolved, e.To)
				}
			}
		}
		return resolved
	}

	r, moved := New(store), false
	r.chunkYieldHook = func() {
		if moved || len(targets()) != 1 {
			return
		}
		moved = true
		component := *store.GetNode("shop/Widget.vue::Widget")
		store.EvictFile("shop/Widget.vue")
		component.ID, component.FilePath = "lib/shop/Widget.vue::Widget", "lib/shop/Widget.vue"
		store.AddBatch([]*graph.Node{&component}, nil)
	}
	r.ResolveAll()

	require.True(t, moved)
	require.Contains(t, targets(), "lib/shop/Widget.vue::Widget")
}

// A function moves while a full pass has resolved one of two calls to it. The
// pass reads its name again for the other call, and a pass of the same resolver
// that runs in between finds it in its new file as well.
func TestInterleavedMoveIsReadAgain(t *testing.T) {
	t.Setenv("GORTEX_RESOLVE_CHUNK", "1")
	t.Setenv("GORTEX_RESOLVE_CHUNK_SIZE", "1")
	for writer, sameResolver := range map[string]bool{"another writer": false, "the same resolver": true} {
		t.Run(writer, func(t *testing.T) {
			g := graph.New()
			declare := func(file, name string, calls ...string) {
				fn := &graph.Node{ID: "repo/app/" + file + "::" + name, Kind: graph.KindFunction, Name: name,
					FilePath: "repo/app/" + file, RepoPrefix: "repo", Language: "go"}
				var edges []*graph.Edge
				for _, called := range calls {
					edges = append(edges, &graph.Edge{From: fn.ID, To: graph.UnresolvedMarker + called, Kind: graph.EdgeCalls, FilePath: fn.FilePath, Line: 3})
				}
				g.AddBatch([]*graph.Node{fn}, edges)
			}
			target := func(id string) string {
				edges := g.GetOutEdges(id)
				require.Len(t, edges, 1)
				return edges[0].To
			}
			declare("old.go", "Helper")
			declare("first.go", "First", "Helper")
			declare("second.go", "Second", "Helper")

			r := New(g)
			var open []string
			r.chunkYieldHook = func() {
				if open != nil {
					return
				}
				for _, id := range []string{"repo/app/first.go::First", "repo/app/second.go::Second"} {
					if graph.IsUnresolvedTarget(target(id)) {
						open = append(open, id)
					}
				}
				g.EvictFile("repo/app/old.go")
				declare("new.go", "Helper")
				if sameResolver {
					declare("edited.go", "Edited", "Helper")
					r.ResolveFilesAndIncoming([]string{"repo/app/edited.go"})
				}
			}
			r.ResolveAll()

			require.Len(t, open, 1)
			require.Equal(t, "repo/app/new.go::Helper", target(open[0]))
			if sameResolver {
				require.Equal(t, "repo/app/new.go::Helper", target("repo/app/edited.go::Edited"))
			}
		})
	}
}
