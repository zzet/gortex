package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
)

// writeCalledRepository is a repository with a library that others can call.
func writeCalledRepository(t *testing.T) config.RepoEntry {
	t.Helper()
	repo := writeCallRepository(t, "second")
	require.NoError(t, os.Mkdir(filepath.Join(repo, "lib"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "lib", "lib.go"), []byte("package lib\n\nfunc Serve() {}\n"), 0o644))
	return config.RepoEntry{Path: repo, Workspace: "shared"}
}

// addCallsOf adds calls of name to the first repository, more than one pass
// resolves. They wait for a definition of the name in that library.
func (s *lateStart) addCallsOf(name string) {
	const caller = "first/main.go"
	edges := []*graph.Edge{{From: caller, To: "second/lib/lib.go", Kind: graph.EdgeImports, FilePath: caller, Line: 1}}
	for i := range 4*graph.MaxIncomingSourceCandidateRows + 1 {
		edges = append(edges, &graph.Edge{From: caller + "::main", To: graph.UnresolvedMarker + name, Kind: graph.EdgeCalls, FilePath: caller, Line: 100 + i})
	}
	s.store.AddBatch(nil, edges)
}

// The start skips the whole-graph pass after the enrichment, and the next start
// finds nothing changed. A caller that this one leaves unlinked stays so.
func TestStartLinksEveryCallerOfAnEnrichedDefinition(t *testing.T) {
	lateStartEnv(t)
	cm, store := lateStartConfig(t), openWarmupWorkStore(t)
	require.NoError(t, cm.Global().AddRepo(config.RepoEntry{Path: writeCallRepository(t, "first"), Workspace: "shared"}))
	require.NoError(t, cm.Global().AddRepo(writeCalledRepository(t)))
	s := newLateStart(t, store, cm)
	s.provider.enrich = func(g graph.Store, root string) {
		if filepath.Base(root) == "second" {
			file := g.GetNode("second/lib/lib.go")
			g.AddNode(&graph.Node{ID: "second/lib/lib.go::Added", Kind: graph.KindFunction, Name: "Added", FilePath: file.FilePath, Language: "go",
				RepoPrefix: file.RepoPrefix, WorkspaceID: file.WorkspaceID, ProjectID: file.ProjectID, StartLine: 50, EndLine: 51})
		}
	}
	s.at("deferred_passes_all", func() { s.addCallsOf("Added") })
	s.run(context.Background(), t)
	require.NoError(t, s.warmup.resolveErr)
	left := len(store.GetInEdges(graph.UnresolvedMarker + "Added"))
	s.close()

	again := newLateStart(t, store, cm)
	again.run(context.Background(), t)
	require.Equal(t, []int{0, 0}, []int{left, len(store.GetInEdges(graph.UnresolvedMarker + "Added"))}, "unlinked callers after the start and after the next")
	require.Empty(t, store.AllRepoWork())
}

// The same for the callers of a repository that is added during the start.
func TestStartLinksEveryCallerOfALateRepository(t *testing.T) {
	lateStartEnv(t)
	cm := lateStartConfig(t)
	require.NoError(t, cm.Global().AddRepo(config.RepoEntry{Path: writeCallRepository(t, "first"), Workspace: "shared"}))
	s := newLateStart(t, openWarmupWorkStore(t), cm)
	s.at("end_batch", func() {
		_, err := s.mi.TrackRepoCtx(context.Background(), writeCalledRepository(t))
		require.NoError(t, err)
		s.addCallsOf("Serve")
	})
	s.run(context.Background(), t)
	require.NoError(t, s.warmup.resolveErr)
	require.Equal(t, 1, s.lateRounds())
	require.Empty(t, s.store.GetInEdges(graph.UnresolvedMarker+"Serve"))
}
