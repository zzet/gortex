package indexer

import (
	"testing"
	"time"
)

const scopeTestBudget = 5 * time.Second

// mustScope fails when the walk could not settle the scope.
func mustScope(t *testing.T, idx *Indexer, rel string) bool {
	t.Helper()
	indexable, walked := idx.ScopeIndexability(rel, scopeTestBudget)
	if !walked {
		t.Fatalf("ScopeIndexability(%q) did not finish; expected a verdict", rel)
	}
	return indexable
}
