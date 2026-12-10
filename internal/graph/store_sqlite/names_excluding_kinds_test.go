package store_sqlite

import (
	"fmt"
	"slices"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// The id step of FindNodesByNamesExcludingKinds must not read table rows:
// that is the whole saving over a filtered single SELECT on a WITHOUT ROWID
// table.
func TestNamesExcludingKindsIDQueryIsACoveringIndexSearch(t *testing.T) {
	s := openPayloadStore(t)
	plan := planOf(t, s, namesExcludingKindsIDQuery(2, 2), "a", "b", 0, "local", "param")
	require.Contains(t, plan, "COVERING INDEX nodes_by_name", plan)
}

// The id step of FindNodesByNamesInRepoLanguagesExcludingKinds must not read
// table rows either: an excluded row's table row is never read.
func TestRepoNamesExcludingKindsIDQueryIsACoveringIndexSearch(t *testing.T) {
	s := openPayloadStore(t)
	plan := planOf(t, s, repoNamesExcludingKindsIDQuery(2, 2), "a", "b", 0, "app", "local", "param")
	require.Contains(t, plan, "COVERING INDEX nodes_by_name", plan)
}

func repoNamesKindsFixture() []*graph.Node {
	var nodes []*graph.Node
	kinds := []graph.NodeKind{graph.KindFunction, graph.KindMethod, graph.KindType, graph.KindInterface, graph.KindVariable,
		graph.KindConstant, graph.KindField, graph.KindParam, graph.KindLocal, graph.KindImport, graph.KindEnumMember}
	for _, repo := range []string{"app", "lib"} {
		for _, lang := range []string{"go", "", "python"} {
			for _, name := range []string{"err", "Close", "Widget"} {
				for i, kind := range kinds {
					nodes = append(nodes, &graph.Node{
						ID:   fmt.Sprintf("%s/%s/f%d.x::%s#%s", repo, lang, i, name, kind),
						Kind: kind, Name: name, FilePath: fmt.Sprintf("%s/%s/f%d.x", repo, lang, i),
						RepoPrefix: repo, Language: lang,
					})
				}
			}
		}
	}
	return nodes
}

func nodeIDsByName(hits map[string][]*graph.Node) map[string][]string {
	out := make(map[string][]string, len(hits))
	for name, nodes := range hits {
		for _, n := range nodes {
			out[name] = append(out[name], n.ID)
		}
	}
	return out
}

func sortedNodeIDsByName(hits map[string][]*graph.Node) map[string][]string {
	out := nodeIDsByName(hits)
	for _, ids := range out {
		sort.Strings(ids)
	}
	return out
}

// Excluding kinds on the repository-and-language read keeps exactly the rows
// of the full read whose kind is not excluded, on the store form, the in-Go
// fallback and the correlated resolver-scope read alike, in the order the
// resolver-scope read gives the full rows.
func TestRepoLanguageNamesExcludingKindsMatchesFilteredRead(t *testing.T) {
	s := openPayloadStore(t)
	mem := graph.New()
	s.AddBatch(repoNamesKindsFixture(), nil)
	mem.AddBatch(repoNamesKindsFixture(), nil)
	exclude := []graph.NodeKind{graph.KindParam, graph.KindLocal, graph.KindField, graph.KindImport}
	names := []string{"err", "Close", "Widget", "absent", "err"}

	filter := func(hits map[string][]*graph.Node) map[string][]*graph.Node {
		out := map[string][]*graph.Node{}
		for name, nodes := range hits {
			for _, n := range nodes {
				if !slices.Contains(exclude, n.Kind) {
					out[name] = append(out[name], n)
				}
			}
		}
		return out
	}
	for _, languages := range [][]string{{"go", ""}, {"python"}, nil} {
		want := sortedNodeIDsByName(filter(s.FindNodesByNamesInRepoLanguages(names, "app", languages)))
		require.NotEmpty(t, want)
		require.Equal(t, want, sortedNodeIDsByName(s.FindNodesByNamesInRepoLanguagesExcludingKinds(names, "app", languages, exclude)), languages)
		require.Equal(t, want, sortedNodeIDsByName(graph.FindNodesByNamesInRepoLanguagesExcludingKinds(mem, names, "app", languages, exclude)), languages)
		hidden := struct{ graph.Store }{s} // no backend capability: the in-Go filter
		require.Equal(t, want, sortedNodeIDsByName(graph.FindNodesByNamesInRepoLanguagesExcludingKinds(hidden, names, "app", languages, exclude)), languages)

		full := graph.ResolverNameScope{RepoPrefix: "app", Languages: languages, Names: names}
		cut := full
		cut.ExcludeKinds = exclude
		all := full
		all.AllRepos = true
		allCut := all
		allCut.ExcludeKinds = exclude
		got, err := s.FindNodesByResolverNameScopes([]graph.ResolverNameScope{full, cut, all, allCut})
		require.NoError(t, err)
		require.Equal(t, nodeIDsByName(filter(got[0])), nodeIDsByName(got[1]), "repository scope, in order")
		require.Equal(t, nodeIDsByName(filter(got[2])), nodeIDsByName(got[3]), "every-repository scope, in order")
		require.Equal(t, want, sortedNodeIDsByName(got[1]))
	}
}
