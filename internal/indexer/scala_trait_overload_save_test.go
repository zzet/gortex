//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func scalaGraphRows(g graph.Store) []string {
	var rows []string
	for _, n := range g.AllNodes() {
		rows = append(rows, fmt.Sprintf("node %s %s %s %d-%d %v", n.ID, n.Kind, n.Name, n.StartLine, n.EndLine, n.Meta["methods"]))
	}
	for _, e := range g.AllEdges() {
		rows = append(rows, fmt.Sprintf("edge %s %s %s %s:%d", e.From, e.Kind, e.To, e.FilePath, e.Line))
	}
	slices.Sort(rows)
	return rows
}

func TestIncrementalSaveKeepsScalaTraitOverloads(t *testing.T) {
	const (
		head   = "package app\n\ntrait Sink {\n"
		first  = "  def put(a: Int): Unit = first(a)\n"
		second = "  def put(a: String): Unit = second(a)\n"
		tail   = "}\n"
		helper = "package app\n\nobject Helper {\n  def first(a: Int): Unit = {}\n\n  def second(a: String): Unit = {}\n\n  def run(s: Sink): Unit = s.put(1)\n}\n"
	)
	index := func(t *testing.T, dir, text string) (*Indexer, graph.Store) {
		t.Helper()
		writeFile(t, filepath.Join(dir, "Sink.scala"), text)
		writeFile(t, filepath.Join(dir, "Helper.scala"), helper)
		idx, store := newSQLiteIndexer(t)
		idx.SetRootPath(dir)
		_, err := idx.Index(dir)
		require.NoError(t, err)
		return idx, store
	}

	dir := t.TempDir()
	idx, store := index(t, dir, head+first+tail)
	path := filepath.Join(dir, "Sink.scala")
	for _, step := range []struct {
		name, text string
		methods    []string
	}{
		{"overload added", head + first + second + tail, []string{"Sink.scala::Sink.put", "Sink.scala::Sink.put_L5"}},
		{"first overload removed", head + second + tail, []string{"Sink.scala::Sink.put"}},
	} {
		writeFile(t, path, step.text)
		_, err := idx.IncrementalReindexPaths(dir, []string{path})
		require.NoError(t, err)

		var methods []string
		for _, n := range store.AllNodes() {
			if n.Kind == graph.KindMethod && n.FilePath == "Sink.scala" {
				methods = append(methods, n.ID)
			}
		}
		require.ElementsMatch(t, step.methods, methods, step.name)

		_, fresh := index(t, t.TempDir(), step.text)
		require.Equal(t, scalaGraphRows(fresh), scalaGraphRows(store), step.name)
	}
}
