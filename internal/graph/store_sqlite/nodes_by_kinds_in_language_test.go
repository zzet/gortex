package store_sqlite

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestNodesByKindsInLanguageReadsOnlyThatLanguage(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "store.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	node := func(id, language string, kind graph.NodeKind) *graph.Node {
		return &graph.Node{ID: id, Name: id, Kind: kind, Language: language, FilePath: "f", RepoPrefix: "r", Meta: map[string]any{"mark": id}}
	}
	store.AddBatch([]*graph.Node{
		node("b", "swift", graph.KindMethod), node("a", "swift", graph.KindFunction),
		node("c", "swift", graph.KindType), node("d", "python", graph.KindMethod),
	}, nil)

	kinds := []graph.NodeKind{graph.KindMethod, graph.KindFunction}
	got := store.NodesByKindsInLanguage("swift", kinds)
	require.Len(t, got, 2)
	require.Equal(t, []string{"a", "b"}, []string{got[0].ID, got[1].ID})
	require.Equal(t, "a", got[0].Meta["mark"])
	require.Empty(t, store.NodesByKindsInLanguage("swift", nil))

	rows, err := store.db.Query("EXPLAIN QUERY PLAN "+nodesByKindsInLanguageSQL(2), 0, "swift", "method", "function")
	require.NoError(t, err)
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		plan = append(plan, detail)
	}
	require.NoError(t, rows.Err())
	require.Contains(t, strings.Join(plan, "\n"), "(view_gen=? AND kind=? AND language=?)")
}
