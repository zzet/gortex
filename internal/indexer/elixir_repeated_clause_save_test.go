//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"path/filepath"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func elixirGraphRows(g graph.Store) []string {
	var rows []string
	for _, n := range g.AllNodes() {
		rows = append(rows, fmt.Sprintf("node %s %s %s %d-%d", n.ID, n.Kind, n.Name, n.StartLine, n.EndLine))
	}
	for _, e := range g.AllEdges() {
		rows = append(rows, fmt.Sprintf("edge %s %s %s %s:%d", e.From, e.Kind, e.To, e.FilePath, e.Line))
	}
	sort.Strings(rows)
	return rows
}

const elixirSaveCaller = `defmodule Caller do
  def run(x) do
    M.handle(x)
    M.show(x)
  end
end
`

func elixirFreshRows(t *testing.T, content string) []string {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "m.ex"), content)
	writeFile(t, filepath.Join(dir, "caller.ex"), elixirSaveCaller)
	idx, store := newSQLiteIndexer(t)
	idx.SetRootPath(dir)
	_, err := idx.Index(dir)
	require.NoError(t, err)
	return elixirGraphRows(store)
}

func TestIncrementalSaveKeepsRepeatedElixirDeclarations(t *testing.T) {
	const head = "defmodule M do\n  def first, do: :ok\n  def second, do: :ok\n\n"
	const clauseA = "  def handle(:a) do\n    first()\n  end\n"
	const clauseB = "  def handle(:b), do: second()\n"
	const tail = "end\n\n"
	const implA = "defimpl Show, for: A do\n  def show(v), do: M.first()\nend\n"
	const implB = "defimpl Show, for: B do\n  def show(v), do: M.second()\nend\n"

	once := head + clauseA + tail + implA
	twice := head + clauseA + clauseB + tail + implA + implB
	second := head + clauseB + tail + implB

	dir := t.TempDir()
	path := filepath.Join(dir, "m.ex")
	writeFile(t, path, once)
	writeFile(t, filepath.Join(dir, "caller.ex"), elixirSaveCaller)
	idx, store := newSQLiteIndexer(t)
	idx.SetRootPath(dir)
	_, err := idx.Index(dir)
	require.NoError(t, err)

	callLines := func(from string) []int {
		var lines []int
		for _, e := range store.GetOutEdges(from) {
			if e.Kind == graph.EdgeCalls {
				lines = append(lines, e.Line)
			}
		}
		sort.Ints(lines)
		return lines
	}
	require.Equal(t, []int{6}, callLines("m.ex::M.handle"))
	require.Equal(t, elixirFreshRows(t, once), elixirGraphRows(store))

	for _, step := range []struct {
		name, content string
		handle        []int
		shows         map[string][]int
	}{
		{"repeats added", twice, []int{6, 8}, map[string][]int{"m.ex::show": {12}, "m.ex::show_L15": {15}}},
		{"first ones removed", second, []int{5}, map[string][]int{"m.ex::show": {9}, "m.ex::show_L15": nil}},
	} {
		writeFile(t, path, step.content)
		_, err = idx.IncrementalReindexPaths(dir, []string{path})
		require.NoError(t, err)
		require.Equal(t, step.handle, callLines("m.ex::M.handle"), step.name)
		for id, lines := range step.shows {
			require.Equal(t, lines, callLines(id), step.name+" "+id)
		}
		require.Equal(t, elixirFreshRows(t, step.content), elixirGraphRows(store), step.name)
	}
}

func TestElixirCallersStillFindAFunctionWithRepeatedClauses(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "m.ex"), `defmodule M do
  defmacro __using__(_) do
    quote do
      def init(arg), do: arg
    end
  end

  def init(arg), do: arg
  def sum(list), do: sum(list, 0)
  defp sum([], acc), do: acc
  defp sum([head | tail], acc), do: sum(tail, acc + head)
end

defprotocol Show do
  def show(value)
end

defimpl Show, for: A do
  def show(value), do: value
end

defimpl Show, for: B do
  def show(value), do: value
end
`)
	writeFile(t, filepath.Join(dir, "caller.ex"), `defmodule Caller do
  def run(x) do
    M.init(x)
    M.sum(x)
    Show.show(x)
  end
end
`)
	idx, store := newSQLiteIndexer(t)
	idx.SetRootPath(dir)
	_, err := idx.Index(dir)
	require.NoError(t, err)

	var targets []string
	for _, e := range store.GetOutEdges("caller.ex::Caller.run") {
		if e.Kind == graph.EdgeCalls {
			targets = append(targets, e.To)
		}
	}
	require.ElementsMatch(t, []string{"m.ex::M.init", "m.ex::M.sum", "m.ex::show"}, targets)
}
