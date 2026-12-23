package indexer

import (
	"context"
	"slices"
	"testing"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// routedStack lists what a checkout's route composes over the base corpus,
// oldest first: its commit generation, then its working-tree chain.
func routedStack(t *testing.T, f *coordinatorFixture, c *CheckoutCoordinator) []int64 {
	t.Helper()
	route, found, err := f.catalog.GetCheckoutRoute(context.Background(), c.checkoutID)
	if err != nil || !found {
		t.Fatalf("route of %s: found=%v err=%v", c.checkoutID, found, err)
	}
	members := c.dirtyChainMembers(context.Background(), route.DirtyGenerationID)
	slices.Reverse(members)
	return append([]int64{route.CommitGenerationID}, members...)
}

// assertPropagationParity is the clean-index oracle for these tests. The
// working-tree builds stamp per-file extraction
// fingerprints (source_*_fingerprint) on file nodes — bookkeeping a whole
// index never writes — so nodes and edges are compared through the
// fingerprint-neutral reader, strictly, and every other surface (files, symbol
// FTS, semantic binding types, constant values) through the strict harness.
func assertPropagationParity(t *testing.T, store *store_sqlite.Store, chain []int64, repoDir, label string) cleanParityResult {
	t.Helper()
	clean := builderOpenStore(t, "neutral-"+label)
	builderIndex(t, clean, repoDir)
	composed := fingerprintNeutralReader{dirtyChainComposed(t, store, chain)}
	flat := fingerprintNeutralReader{clean.AtGeneration(0)}
	result := assertCleanIndexParityChain(t, store, chain, repoDir, label, false)
	if !result.FilesEqual || !result.SymbolFTSEqual || !result.SemanticEqual || !result.ConstantsEqual || !result.MasksValid {
		return result
	}
	composedNodes, cleanNodes := builderRenderNodes(composed.AllNodes()), builderRenderNodes(flat.AllNodes())
	composedEdges, cleanEdges := builderRenderEdges(composed.AllEdges()), builderRenderEdges(flat.AllEdges())
	neutral := cleanParityResult{
		NodesEqual: slices.Equal(composedNodes, cleanNodes), EdgesEqual: slices.Equal(composedEdges, cleanEdges),
		FilesEqual: true, SymbolFTSEqual: true, SemanticEqual: true, ConstantsEqual: true, SearchProbesEqual: true,
		MasksValid: true, ReaderSurfaceAgree: true,
	}
	if !neutral.NodesEqual {
		neutral.Diffs = append(neutral.Diffs, parityDiff("nodes", composedNodes, cleanNodes)...)
	}
	if !neutral.EdgesEqual {
		neutral.Diffs = append(neutral.Diffs, parityDiff("edges", composedEdges, cleanEdges)...)
	}
	return neutral
}
