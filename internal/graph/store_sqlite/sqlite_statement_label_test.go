package store_sqlite

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStatementLabelKeepsWhatTellsCallersApart(t *testing.T) {
	columns := "n.id, " + strings.Repeat("n.some_column_name, ", 20) + "n.meta"
	for _, tc := range []struct {
		name, query, want string
		contains          []string
	}{
		{name: "empty", query: "", want: ""},
		{name: "short", query: "SELECT id FROM nodes WHERE kind IN (?,?,?,?,?)", want: "SELECT id FROM nodes WHERE kind IN (?,?,?,?,?)"},
		{name: "one line", query: "SELECT id\n\t\tFROM nodes\n\t\tWHERE view_gen = ?", want: "SELECT id FROM nodes WHERE view_gen = ?"},
		{name: "full rows", query: "SELECT " + columns + "\nFROM nodes AS n WHERE n.repo_prefix = ? AND n.view_gen = ?",
			contains: []string{"SELECT n.id, ", " ... FROM nodes AS n WHERE n.repo_prefix = ? AND n.view_gen = ?"}},
		{name: "lower case", query: "select " + columns + " from nodes as n where n.id = ?",
			contains: []string{" ... from nodes as n where n.id = ?"}},
		{name: "subquery in the column list",
			query:    "SELECT (SELECT text FROM symbol_ids WHERE key = to_key), ')', instr(meta, '('), " + columns + " FROM edges WHERE view_gen = ?",
			contains: []string{"SELECT (SELECT text FROM symbol_ids", " ... FROM edges WHERE view_gen = ?"}},
		{name: "common table",
			query:    "WITH scoped AS MATERIALIZED (SELECT " + columns + " FROM nodes AS n) SELECT s.id FROM scoped AS s JOIN edges AS e ON e.from_id = s.id",
			contains: []string{"WITH scoped AS MATERIALIZED (SELECT n.id", " ... FROM scoped AS s JOIN edges AS e"}},
		{name: "only a nested FROM", query: "SELECT EXISTS (SELECT " + columns + " FROM nodes AS n WHERE n.kind <> ?)",
			contains: []string{"SELECT EXISTS (", " ... FROM nodes AS n WHERE n.kind <> ?)"}},
		{name: "placeholder list", query: "SELECT id FROM edges WHERE file_path IN (" + strings.Repeat("?,", 500) + "?) AND kind = ?",
			want: "SELECT id FROM edges WHERE file_path IN (?,...) AND kind = ?"},
		{name: "numbered placeholders", query: "SELECT id FROM edges WHERE id IN (?1, ?2, ?3, " + strings.Repeat("?4, ", 200) + "?5) AND kind = ?6",
			want: "SELECT id FROM edges WHERE id IN (?,...) AND kind = ?6"},
		{name: "no FROM", query: "UPDATE nodes SET " + strings.Repeat("column_name = ?, ", 40) + "meta = ?",
			contains: []string{"UPDATE nodes SET column_name = ?"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := statementLabel(tc.query)
			require.LessOrEqual(t, len(got), statementLabelMax)
			if tc.contains == nil {
				require.Equal(t, tc.want, got)
			}
			for _, want := range tc.contains {
				require.Contains(t, got, want)
			}
		})
	}
	huge := "SELECT id FROM nodes WHERE id IN (" + strings.Repeat("'some literal', ", 1<<16) + "'')"
	require.Len(t, statementLabel(huge), statementLabelMax, "a very long statement is cut, not scanned to its end")
}
