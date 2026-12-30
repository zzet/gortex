package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestSQLExtractorMaterializedView(t *testing.T) {
	for src, want := range map[string]string{
		"CREATE MATERIALIZED VIEW totals AS SELECT 1;":                                      "a.sql::totals",
		"CREATE OR REPLACE MATERIALIZED VIEW totals AS SELECT 1;":                           "a.sql::totals",
		"CREATE MATERIALIZED VIEW IF NOT EXISTS sales.totals AS SELECT 1 WITH NO DATA;":     "a.sql::sales.totals",
		"CREATE MATERIALIZED VIEW \"Totals\" (a, b) AS SELECT 1, 2;":                        "a.sql::Totals",
		"CREATE MATERIALIZED VIEW totals TO target AS SELECT a FROM events;":                "a.sql::totals",
		"CREATE MATERIALIZED VIEW totals ENGINE = MergeTree ORDER BY a AS SELECT a FROM t;": "a.sql::totals",
	} {
		t.Run(src, func(t *testing.T) {
			res, err := NewSQLExtractor().Extract("a.sql", []byte(src))
			require.NoError(t, err)

			views := nodesOfKind(res.Nodes, graph.KindType)
			require.Len(t, views, 1)
			assert.Equal(t, want, views[0].ID)
			assert.Equal(t, "view", views[0].Meta["sql_type"])
		})
	}
}
