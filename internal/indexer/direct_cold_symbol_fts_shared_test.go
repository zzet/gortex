package indexer

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func searchAll(t *testing.T, store graph.SymbolSearcher, query string) []graph.SymbolHit {
	t.Helper()
	hits, err := store.SearchSymbols(query, 50)
	require.NoError(t, err)
	return hits
}

// errInjectedFTSWrite stands in for whatever ends a rebuild half-way.
var errInjectedFTSWrite = errors.New("injected symbol FTS write failure")
