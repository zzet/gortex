package store_sqlite

import (
	"context"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func openKeySweepStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "sweep.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	return s
}

func sweepNow(t testing.TB, s *Store) edgeKeySweep {
	t.Helper()
	var w edgeKeySweep
	require.Eventually(t, func() bool {
		err := s.sweepEdgeKeys(t.Context(), &w)
		if err != nil {
			require.ErrorIs(t, err, ErrMaintenanceBusy)
		}
		return err == nil
	}, 30*time.Second, time.Millisecond)
	return w
}

func edgeTextRows(t testing.TB, s *Store) []string {
	t.Helper()
	return equivalenceRowsOf(t, s, `SELECT id, view_gen, from_id, to_id, kind, file_path, line, meta FROM edges_text ORDER BY id`)
}

func equivalenceRowsOf(t testing.TB, s *Store, query string) []string {
	t.Helper()
	rows, err := s.db.Query(query)
	require.NoError(t, err)
	defer rows.Close()
	columns, err := rows.Columns()
	require.NoError(t, err)
	values, into := make([]any, len(columns)), make([]any, len(columns))
	for i := range values {
		into[i] = &values[i]
	}
	var out []string
	for rows.Next() {
		require.NoError(t, rows.Scan(into...))
		out = append(out, fmt.Sprintf("%v", values))
	}
	require.NoError(t, rows.Err())
	return out
}

// requireExactKeys fails unless the dictionaries hold the keys edges name, the
// empty text, and nothing else.
func requireExactKeys(t testing.TB, s *Store) {
	t.Helper()
	for _, dictionary := range []struct{ table, named string }{
		{"symbol_ids", `SELECT from_key FROM edges UNION SELECT to_key FROM edges UNION SELECT 0`},
		{"edge_paths", `SELECT file_key FROM edges UNION SELECT 0`},
	} {
		require.Empty(t, equivalenceRowsOf(t, s, `SELECT key, text FROM `+dictionary.table+` WHERE key NOT IN (`+dictionary.named+`)`), "unused keys of %s", dictionary.table)
		require.Empty(t, equivalenceRowsOf(t, s, dictionary.named+` EXCEPT SELECT key FROM `+dictionary.table), "keys without a text in %s", dictionary.table)
	}
}

func sweepEdge(from, to, file string) *graph.Edge {
	return &graph.Edge{From: from, To: to, Kind: graph.EdgeCalls, FilePath: file, Line: 1, Confidence: 1}
}

func TestKeySweepKeepsWhatEdgesName(t *testing.T) {
	s := openKeySweepStore(t)
	var base, layer []*graph.Edge
	for i := range 300 {
		file := fmt.Sprintf("a/f%d.go", i%20)
		base = append(base, sweepEdge(fmt.Sprintf("%s::F%d", file, i), fmt.Sprintf("unresolved::T%d", i), file))
		layer = append(layer, sweepEdge(fmt.Sprintf("%s::L%d", file, i), base[i].From, file))
	}
	require.NoError(t, s.AddBatchChecked(nil, base))
	require.NoError(t, s.AtGeneration(7).AddBatchChecked(nil, layer))

	before := edgeTextRows(t, s)
	require.Zero(t, sweepNow(t, s).removed, "every key is in use")
	require.Equal(t, before, edgeTextRows(t, s))

	// The base forgets a third of its edges. The layer still names their sources.
	var gone []*graph.Edge
	for i := 0; i < len(base); i += 3 {
		gone = append(gone, base[i])
	}
	s.RemoveEdgesExact(gone)
	before = edgeTextRows(t, s)
	require.Len(t, before, len(base)+len(layer)-len(gone))
	require.EqualValues(t, len(gone), sweepNow(t, s).removed, "one target of each deleted edge")
	require.Equal(t, before, edgeTextRows(t, s))
	requireExactKeys(t, s)

	// A text that comes back gets a key that was never used.
	var last int64
	require.NoError(t, s.db.QueryRow(`SELECT seq FROM sqlite_sequence WHERE name = 'symbol_ids'`).Scan(&last))
	require.NoError(t, s.AddBatchChecked(nil, gone[:1]))
	var key int64
	require.NoError(t, s.db.QueryRow(`SELECT key FROM symbol_ids WHERE text = ?`, gone[0].To).Scan(&key))
	require.Equal(t, last+1, key)
}

// What the sweep read is old by the time it deletes.
func TestKeySweepAsksAgainBeforeItDeletes(t *testing.T) {
	s := openKeySweepStore(t)
	old := []*graph.Edge{sweepEdge("a.go::A", "a.go::B", "a.go"), sweepEdge("b.go::A", "b.go::B", "b.go"), sweepEdge("c.go::A", "c.go::B", "c.go")}
	kept := sweepEdge("k.go::A", "k.go::B", "k.go")
	require.NoError(t, s.AddBatchChecked(nil, append(slices.Clone(old), kept)))
	s.RemoveEdgesExact(old)

	var w edgeKeySweep
	require.NoError(t, w.read(t.Context(), s))
	require.Len(t, w.unused[0].keys, 6)
	require.Len(t, w.unused[1].keys, 3)

	require.NoError(t, s.AddBatchChecked(nil, old[:1]))
	require.NoError(t, s.AtGeneration(9).AddBatchChecked(nil, []*graph.Edge{sweepEdge(kept.From, old[1].To, old[1].FilePath)}))
	before := edgeTextRows(t, s)
	require.NoError(t, s.sweepEdgeKeys(t.Context(), &w))
	require.EqualValues(t, 6+3-3-2, w.removed)
	require.Equal(t, before, edgeTextRows(t, s))
	requireExactKeys(t, s)
}

func TestKeySweepGivesWay(t *testing.T) {
	s := openKeySweepStore(t)
	edges := []*graph.Edge{sweepEdge("a.go::A", "a.go::B", "a.go"), sweepEdge("b.go::A", "b.go::B", "b.go")}
	require.NoError(t, s.AddBatchChecked(nil, edges))
	s.RemoveEdgesExact(edges[:1])

	release := s.AnnounceWrite()
	var w edgeKeySweep
	require.ErrorIs(t, s.sweepEdgeKeys(t.Context(), &w), ErrMaintenanceBusy)
	release()
	require.NotEmpty(t, w.unused, "it keeps what it found")
	require.True(t, func() bool { w.seen = edgeRowsWritten.Load(); return w.due(t.Context(), s) }(), "and goes on as soon as it is quiet")
	require.NoError(t, s.sweepEdgeKeys(t.Context(), &w))
	require.EqualValues(t, 3, w.removed)
	requireExactKeys(t, s)
}

func TestKeySweepIsDueAfterEnoughWrites(t *testing.T) {
	old := edgeKeySweepMinRows
	edgeKeySweepMinRows = 100
	t.Cleanup(func() { edgeKeySweepMinRows = old })
	path := filepath.Join(t.TempDir(), "due.sqlite")
	s, err := Open(path)
	require.NoError(t, err)
	write := func(name string, count int) {
		var edges []*graph.Edge
		for i := range count {
			edges = append(edges, sweepEdge(fmt.Sprintf("%s.go::F%d", name, i), "x.go::X", name+".go"))
		}
		require.NoError(t, s.AddBatchChecked(nil, edges))
	}
	// Other tests of the process may write edges in between: look until quiet.
	quiet := func(w *edgeKeySweep) bool {
		w.due(t.Context(), s)
		return w.due(t.Context(), s)
	}

	w := newEdgeKeySweep()
	write("a", 40)
	require.False(t, w.due(t.Context(), s), "it was just written")
	require.False(t, quiet(&w), "40 rows")
	write("b", 60)
	require.False(t, w.due(t.Context(), s))
	require.True(t, quiet(&w), "100 rows")
	require.NoError(t, s.sweepEdgeKeys(t.Context(), &w))
	require.False(t, quiet(&w), "swept")

	// The record says so to the next process.
	write("c", 60)
	require.NoError(t, s.Close())
	s, err = Open(path)
	require.NoError(t, err)
	defer func() { require.NoError(t, s.Close()) }()
	w = newEdgeKeySweep()
	require.False(t, quiet(&w), "60 rows since the sweep")
	write("d", 40)
	require.True(t, quiet(&w), "100 rows since the sweep, over two processes")
}

// Sweeps next to a writer and readers with texts in memory: no edge ever loses
// a text, and no read fails.
func TestKeySweepNextToWritesAndReads(t *testing.T) {
	s := openKeySweepStore(t)
	const names = 400
	name := func(i int) string { return fmt.Sprintf("f%d.go::N%d", i%25, i) }
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	var work sync.WaitGroup
	work.Go(func() {
		random := rand.New(rand.NewPCG(1, 2))
		for round := 0; ctx.Err() == nil; round++ {
			g := s.AtGeneration(int64(random.IntN(3) * 5))
			edges := make([]*graph.Edge, 40)
			for i := range edges {
				from, to := name(random.IntN(names)), name(random.IntN(names))
				if i%4 == 0 {
					to = "unresolved::" + to
				}
				edges[i] = sweepEdge(from, to, strings.Split(from, "::")[0])
			}
			if err := g.AddBatchChecked(nil, edges); err != nil {
				t.Errorf("write: %v", err)
				return
			}
			g.RemoveEdgesExact(edges[:20])
			for _, e := range edges[20:30] {
				old := e.To
				e.To = name(random.IntN(names))
				g.ReindexEdge(e, old)
			}
			if round%10 == 0 {
				g.EvictFile(fmt.Sprintf("f%d.go", random.IntN(25)))
			}
			// Without a gap the log grows until all maintenance waits for it to
			// shrink, and it cannot while the writes go on.
			time.Sleep(2 * time.Millisecond)
		}
	})
	for reader := range 2 {
		work.Go(func() {
			random := rand.New(rand.NewPCG(3, uint64(reader)))
			for ctx.Err() == nil {
				g := s.AtGeneration(int64(random.IntN(3) * 5))
				for _, e := range g.GetOutEdges(name(random.IntN(names))) {
					if e.From == "" || e.To == "" || e.FilePath == "" {
						t.Errorf("edge without a text: %+v", e)
					}
				}
				g.AllEdges()
			}
		})
	}
	// The sweep gives way to every write, so on a busy machine its first
	// removal can take longer than the three seconds.
	var (
		start   = time.Now()
		removed int64
		w       edgeKeySweep
		refusal error
	)
	for ctx.Err() == nil && (removed+w.removed == 0 || time.Since(start) < 3*time.Second) {
		err := s.sweepEdgeKeys(ctx, &w)
		if err == nil {
			require.NoError(t, s.loadEdgeTexts(t.Context(), defaultEdgeTextBytes))
			removed, w = removed+w.removed, edgeKeySweep{}
		} else if ctx.Err() == nil {
			require.ErrorIs(t, err, ErrMaintenanceBusy)
			refusal = err
		}
	}
	cancel()
	work.Wait()
	require.Positive(t, removed+w.removed, "last refusal: %v", refusal)
	sweepNow(t, s)
	requireExactKeys(t, s)
	integrityOK(t, s.db)
}

// Each check is one seek for each generation, in an index that holds the answer.
func TestKeySweepPlanLock(t *testing.T) {
	s := newPlanLockFixture(t)
	for table, want := range map[string][]string{
		"symbol_ids": {"SEARCH edges USING COVERING INDEX edges_by_to (view_gen=? AND to_key=?)", "SEARCH edges USING COVERING INDEX edges_by_from (view_gen=? AND from_key=?)", "SEARCH symbol_ids USING INTEGER PRIMARY KEY (rowid=?)"},
		"edge_paths": {"SEARCH edges USING COVERING INDEX edges_by_file (view_gen=? AND file_key=?)", "SEARCH edge_paths USING INTEGER PRIMARY KEY (rowid=?)"},
	} {
		plan := strings.Join(explainQueryPlanArgs(t, s, deleteUnusedKeysSQL[table], "[1,2]"), "\n")
		for _, step := range want {
			require.Contains(t, plan, step, "%s:\n%s", table, plan)
		}
	}
}

// A sweep may give way after any delete, and a load may fail. Neither may leave a
// node id in memory whose path is gone.
func TestKeySweepThatGaveWayLeavesNoOldTexts(t *testing.T) {
	t.Setenv("GORTEX_SQLITE_EDGE_TEXTS_MB", "0") // only this test loads
	s := openKeySweepStore(t)
	add := func(edges ...*graph.Edge) { require.NoError(t, s.AddBatchChecked(nil, edges)) }
	load := func() { require.NoError(t, s.loadEdgeTexts(t.Context(), defaultEdgeTextBytes)) }

	// A load reads the last chunk again. The ids that matter are in an earlier one.
	fill := func(name string) {
		var edges []*graph.Edge
		for i := range edgeTextChunkKeys {
			edges = append(edges, sweepEdge(fmt.Sprintf("a.go::%s%d", name, i), "x.go::X", "a.go"))
		}
		add(edges...)
	}
	gone := sweepEdge("b.go::F", "x.go::X", "b.go")
	add(gone, sweepEdge("a.go::A", "b.go::F", "a.go"))
	fill("First")
	load()
	s.RemoveEdgesExact([]*graph.Edge{gone})
	var w edgeKeySweep
	require.NoError(t, w.read(t.Context(), s))
	for _, unused := range w.unused {
		_, err := s.deleteUnusedKeys(t.Context(), t.Context(), unused.table, unused.keys)
		require.NoError(t, err)
	}
	add(sweepEdge("c.go::C", "b.go::F", "c.go"))
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	require.Error(t, s.loadEdgeTexts(canceled, defaultEdgeTextBytes))
	require.True(t, s.edgeTextLoader.removed.Load(), "a load that failed forgot nothing")
	load()
	requireLoadedTexts(t, s)
	require.False(t, s.edgeTextLoader.removed.Load())

	// Another process may have deleted a path too.
	gone = sweepEdge("d.go::F", "x.go::X", "d.go")
	add(gone, sweepEdge("a.go::A2", "d.go::F", "a.go"))
	fill("Second")
	load()
	s.RemoveEdgesExact([]*graph.Edge{gone})
	_, err := s.writerDB.Exec(`DELETE FROM edge_paths WHERE text = 'd.go'`)
	require.NoError(t, err)
	add(sweepEdge("e.go::E", "d.go::F", "e.go"))
	load()
	requireLoadedTexts(t, s)
}

// An interrupted read of the edges changes nothing: the sweep stays due.
func TestKeySweepInterruptedReadStaysDue(t *testing.T) {
	s := openKeySweepStore(t)
	require.NoError(t, s.AddBatchChecked(nil, []*graph.Edge{sweepEdge("a.go::A", "a.go::B", "a.go")}))
	w := newEdgeKeySweep()
	before := w
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	require.Error(t, w.read(canceled, s))
	require.Equal(t, before, w)
}

// Deletions before the first look count, and so do those of a process that ended
// before it swept.
func TestKeySweepIsDueAfterEnoughDeletions(t *testing.T) {
	old := edgeKeySweepMinRows
	edgeKeySweepMinRows = 100
	t.Cleanup(func() { edgeKeySweepMinRows = old })
	path := filepath.Join(t.TempDir(), "due.sqlite")
	var s *Store
	open := func() edgeKeySweep {
		var err error
		s, err = Open(path)
		require.NoError(t, err)
		return newEdgeKeySweep()
	}
	quiet := func(w *edgeKeySweep) bool {
		w.due(t.Context(), s)
		return w.due(t.Context(), s)
	}

	w := open()
	var edges []*graph.Edge
	for i := range 150 {
		edges = append(edges, sweepEdge(fmt.Sprintf("a.go::F%d", i), "x.go::X", "a.go"))
	}
	require.NoError(t, s.AddBatchChecked(nil, edges))
	require.True(t, quiet(&w))
	require.NoError(t, s.sweepEdgeKeys(t.Context(), &w))
	require.NoError(t, s.Close())

	w = open()
	fresh := w
	require.False(t, quiet(&w), "nothing since the sweep")
	s.RemoveEdgesExact(edges[:120])
	require.True(t, quiet(&w), "deleted after the first look")
	require.True(t, quiet(&fresh), "deleted before the first look")
	require.NoError(t, s.Close())

	w = open()
	defer func() { require.NoError(t, s.Close()) }()
	require.True(t, quiet(&w), "deleted by the process before")
	require.NoError(t, s.sweepEdgeKeys(t.Context(), &w))
	require.False(t, quiet(&w))
	requireExactKeys(t, s)
}
