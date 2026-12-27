package languages

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func elixirDeclsAndCalls(t *testing.T, src string) ([]string, map[string][]string) {
	t.Helper()
	result, err := NewElixirExtractor().Extract("a.ex", []byte(src))
	require.NoError(t, err)

	var ids []string
	for _, n := range result.Nodes {
		if n.Kind == graph.KindFunction || n.Kind == graph.KindMethod {
			ids = append(ids, n.ID)
		}
	}
	slices.Sort(ids)

	calls := map[string][]string{}
	for _, e := range edgesOfKind(result.Edges, graph.EdgeCalls) {
		calls[e.From] = append(calls[e.From], e.To)
	}
	for _, targets := range calls {
		slices.Sort(targets)
	}
	return ids, calls
}

func TestElixirExtractorCollectsCallsOfEveryClause(t *testing.T) {
	ids, calls := elixirDeclsAndCalls(t, `defmodule M do
  def handle(:a) do
    first()
  end

  def handle(:b) when true do
    second()
  end

  def handle(:c), do: third()
  def handle(x) when x > 0, do: Mod.fourth(x)

  def handle(x, y) do
    fifth(x, y)
  end

  def handle(x, z), do: sixth(x, z)

  defp ready, do: seventh()
end

def top(0), do: zero()

def top(n) do
  positive(n)
end
`)

	assert.Equal(t, []string{"a.ex::M.handle", "a.ex::M.ready", "a.ex::top"}, ids)
	assert.Equal(t, map[string][]string{
		"a.ex::M.handle": {"unresolved::*.fourth", "unresolved::fifth", "unresolved::first", "unresolved::second", "unresolved::sixth", "unresolved::third"},
		"a.ex::M.ready":  {"unresolved::seventh"},
		"a.ex::top":      {"unresolved::positive", "unresolved::zero"},
	}, calls)
}

func TestElixirExtractorKeepsFunctionsOfSeparateBlocksApart(t *testing.T) {
	ids, calls := elixirDeclsAndCalls(t, `defprotocol Show do
  def show(value)
end

defimpl Show, for: A do
  def show(value), do: a(value)
end

defimpl Show, for: B do
  def show(value) do
    b(value)
  end
end

defprotocol Print do
  def show(value)
end

defmodule M do
  defmacro __using__(_) do
    quote do
      def init(arg), do: injected(arg)
    end
  end

  def init(arg), do: own(arg)
end
`)

	assert.Equal(t, []string{
		"a.ex::M.init",
		"a.ex::show", "a.ex::show_L10", "a.ex::show_L16", "a.ex::show_L6",
	}, ids)
	assert.Equal(t, map[string][]string{
		"a.ex::M.init":   {"unresolved::injected", "unresolved::own"},
		"a.ex::show_L6":  {"unresolved::a"},
		"a.ex::show_L10": {"unresolved::b"},
	}, calls)
}
