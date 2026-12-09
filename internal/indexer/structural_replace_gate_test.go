package indexer

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// replaceGateRepo indexes a.go (Target) and b.go (Caller, which calls Target)
// and returns the indexer, its graph and b.go's path.
func replaceGateRepo(t *testing.T) (*Indexer, *graph.Graph, string) {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "go.mod"), "module example.com/a\n\ngo 1.22\n")
	writeFile(t, filepath.Join(dir, "a.go"), "package a\n\nfunc Target() int { return 1 }\n")
	b := filepath.Join(dir, "b.go")
	writeFile(t, b, "package a\n\nfunc Caller() int { return Target() }\n")
	g := graph.New()
	idx := newTestIndexer(g)
	_, err := idx.Index(dir)
	require.NoError(t, err)
	return idx, g, b
}

// replaceGateSave rewrites b.go with one more function, a structural change
// that keeps its call to Target. Each save gets its own mtime: the mtime
// ledger compares mtimes alone, and two saves stamped from the same coarse
// wall-clock tick (Windows) would leave the second one looking unchanged.
func replaceGateSave(t *testing.T, b string, n int) {
	t.Helper()
	src := "package a\n\nfunc Caller() int { return Target() }\n\nfunc Extra" + string(rune('A'+n)) + "() {}\n"
	require.NoError(t, os.WriteFile(b, []byte(src), 0o644))
	stamp := time.Now().Add(time.Duration(2+n) * time.Second)
	require.NoError(t, os.Chtimes(b, stamp, stamp))
}

// Given an indexed caller file, when it is re-indexed by indexFile and by the
// structural batch, then at each writer's hook point (after the eviction,
// before the re-add) the file has no nodes and the gate reports a re-index in
// flight; afterwards the gate is idle with a new sequence. When a writer fails
// inside its window, the gate is idle again once it unwinds.
func TestStructuralReplaceGateMarksTheEvictionGap(t *testing.T) {
	idx, g, b := replaceGateRepo(t)
	type seen struct {
		nodes int
		busy  bool
	}
	windows := map[string][]seen{}
	restore := SetStructuralReplaceHookForTest(func(writer string, paths []string) {
		if writer != "indexFile" && writer != "structuralBatch" {
			return
		}
		require.Equal(t, []string{"b.go"}, paths)
		_, idle := idx.StructuralReplaceState()
		windows[writer] = append(windows[writer], seen{nodes: len(g.GetFileNodes("b.go")), busy: idle != nil})
	})

	before, _ := idx.StructuralReplaceState()
	replaceGateSave(t, b, 0)
	require.NoError(t, idx.indexFile(b, false))
	replaceGateSave(t, b, 1)
	_, err := idx.IncrementalReindexPaths(filepath.Dir(b), []string{b})
	require.NoError(t, err)
	restore()
	assert.Equal(t, map[string][]seen{"indexFile": {{0, true}}, "structuralBatch": {{0, true}}}, windows)
	after, idle := idx.StructuralReplaceState()
	assert.Nil(t, idle)
	assert.Greater(t, after, before+3, "each window moved the sequence at its start and end")
	assert.NotEmpty(t, g.GetFileNodes("b.go"))

	for _, writer := range []string{"indexFile", "structuralBatch"} {
		t.Run("failure in "+writer, func(t *testing.T) {
			idx, _, b := replaceGateRepo(t)
			failed := false
			defer SetStructuralReplaceHookForTest(func(w string, _ []string) {
				if w == writer && !failed {
					failed = true
					panic("store failure inside the window")
				}
			})()
			replaceGateSave(t, b, 0)
			func() {
				defer func() { _ = recover() }()
				if writer == "indexFile" {
					_ = idx.indexFile(b, false)
				} else {
					_, _, _, _ = idx.reindexIncrementalFilesBatched([]string{b}, nil, nil, false)
				}
			}()
			require.True(t, failed, "the %s window was reached", writer)
			_, idle := idx.StructuralReplaceState()
			assert.Nil(t, idle, "the gate ended")
		})
	}
}
