//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/search"
)

// crossRepoLayer returns the cross_repo_* edges the store holds and the ones it
// should hold: one per base edge whose endpoints sit in two different
// non-empty repositories, computed from a plain walk of the base edges rather
// than the scoped candidate queries the indexer uses.
func crossRepoLayer(t *testing.T, g graph.Store) (got, want []string) {
	t.Helper()
	key := func(kind graph.EdgeKind, e *graph.Edge) string {
		return fmt.Sprintf("%s %s -> %s @%s:%d", kind, e.From, e.To, e.FilePath, e.Line)
	}
	for e := range graph.EdgesLightSeq(g, graph.BaseKindsForCrossRepo()...) {
		from, to := g.GetNode(e.From), g.GetNode(e.To)
		if from == nil || to == nil || from.RepoPrefix == "" || to.RepoPrefix == "" || from.RepoPrefix == to.RepoPrefix {
			continue
		}
		parallel, _ := graph.CrossRepoKindFor(e.Kind)
		want = append(want, key(parallel, e))
	}
	var parallelKinds []graph.EdgeKind
	for _, kind := range graph.BaseKindsForCrossRepo() {
		parallel, _ := graph.CrossRepoKindFor(kind)
		parallelKinds = append(parallelKinds, parallel)
	}
	for e := range graph.EdgesLightSeq(g, parallelKinds...) {
		got = append(got, key(e.Kind, e))
	}
	slices.Sort(got)
	slices.Sort(want)
	return slices.Compact(got), slices.Compact(want)
}

// Every cross-repository relationship is materialised by the scoped passes
// (repository frontier on track, file frontier on each edit) exactly as a plain
// walk of the base edges predicts, on the SQLite store whose candidate queries
// skip single-repository generations and drive a dominant repository's frontier
// from the other repositories. Run with -v to log the layer at each step.
func TestCrossRepoLayerMatchesBaseEdgesAcrossScopedPasses(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	library, caller, third := t.TempDir(), t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(library, "go.mod"), "module example.org/library\n")
	writeFile(t, filepath.Join(library, "lib.go"), `package library

type Greeter interface{ Greet() string }

type Base struct{}

func (Base) Name() string { return "base" }

func Hello() {}

func helper() {}

func Wrap() { helper(); Hello() }
`)
	writeFile(t, filepath.Join(caller, "go.mod"), "module example.org/caller\n")
	callerMain := filepath.Join(caller, "main.go")
	writeFile(t, callerMain, `package caller

import library "example.org/library"

type English struct{ library.Base }

func (English) Greet() string { return "hi" }

func Caller() { library.Hello(); library.Wrap(); local() }

func local() {}
`)
	writeFile(t, filepath.Join(caller, "other.go"), `package caller

import library "example.org/library"

func Other() { Caller(); library.Hello() }
`)
	writeFile(t, filepath.Join(third, "go.mod"), "module example.org/third\n")
	writeFile(t, filepath.Join(third, "third.go"), `package third

import library "example.org/library"

func Third() { library.Hello(); library.Wrap() }
`)

	s, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	mi := NewMultiIndexer(s, newTestRegistry(), search.NewNull(), newTestConfigManager(t), zap.NewNop())
	t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })

	check := func(step string, minimum int) {
		t.Helper()
		got, want := crossRepoLayer(t, s)
		t.Logf("%s: %d cross-repo edges\n%s", step, len(got), strings.Join(got, "\n"))
		require.GreaterOrEqual(t, len(want), minimum, "%s: the fixture must hold real cross-repo references", step)
		require.Equal(t, want, got, "%s: cross-repo layer differs from the base edges", step)
	}

	for _, entry := range []config.RepoEntry{
		{Path: library, Name: "lib", Workspace: "shared"},
		{Path: caller, Name: "app", Workspace: "shared"},
		{Path: third, Name: "third", Workspace: "shared"},
	} {
		_, err := mi.TrackRepoCtx(t.Context(), entry)
		require.NoError(t, err)
	}
	check("tracked", 4)

	// Source side: the caller's file is rewritten, so its outgoing parallels
	// must come back through the file frontier.
	writeFile(t, callerMain, `package caller

import library "example.org/library"

// shifted

type English struct{ library.Base }

func (English) Greet() string { return "hello" }

func Caller() { library.Hello(); library.Wrap(); library.Wrap(); local() }

func local() { library.Hello() }
`)
	_, err = mi.incrementalPointRepoRaw("app", callerMain)
	require.NoError(t, err)
	check("caller edited", 5)

	// Target side: the library's file is rewritten, so the parallels arriving
	// from the unchanged callers must come back through the incoming arms.
	writeFile(t, filepath.Join(library, "lib.go"), `package library

// shifted

type Greeter interface{ Greet() string }

type Base struct{}

func (Base) Name() string { return "base" }

func Hello() { println(1) }

func helper() {}

func Wrap() { helper(); Hello() }
`)
	_, err = mi.incrementalPointRepoRaw("lib", filepath.Join(library, "lib.go"))
	require.NoError(t, err)
	check("library edited", 5)
}
