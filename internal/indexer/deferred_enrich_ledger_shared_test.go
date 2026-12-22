package indexer

import (
	"path/filepath"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// seedWatchIndexedFile writes the KindFile node a live re-parse leaves behind
// when semantic enrichment was deferred: present in the graph, stamped with the
// durable graph.MetaReparsePendingEnrichment ledger marker. Returns the graph
// path.
func seedWatchIndexedFile(t *testing.T, g graph.Store, repoPrefix, relPath string) string {
	t.Helper()
	graphPath := filepath.Join(repoPrefix, relPath)
	g.AddBatch([]*graph.Node{{
		ID:         graphPath,
		Kind:       graph.KindFile,
		Name:       filepath.Base(relPath),
		FilePath:   graphPath,
		Language:   "go",
		RepoPrefix: repoPrefix,
		Meta:       map[string]any{graph.MetaReparsePendingEnrichment: true},
	}}, nil)
	return graphPath
}

// pendingLedger reports the repo's durable per-file deferral ledger, read back
// through the graph so the assertion covers persistence rather than the
// indexer's in-memory scope set.
func pendingLedger(t *testing.T, idx *Indexer) []string {
	t.Helper()
	return idx.pendingEnrichFrontier()
}
