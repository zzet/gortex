package indexer

import (
	"context"
	"time"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// staleBaseReleaseAfter is how long an unused checkout with no coordinator may
// keep a replaced committed base alive.
//
// A live coordinator is asked to recompose off such a base
// (basePinRegistry.requestRelease). A parked checkout, or one left dormant by a
// restart, has nobody to ask: its routed layers hold the base, which after a
// re-root is a full copy of the repository, until the release interval of days.
// Each worktree that went quiet between two re-roots holds a copy of its own.
// It is the time an unused reuse layer is kept, for the same reason: the next
// use rebuilds two small layers.
const staleBaseReleaseAfter = 15 * time.Minute

// staleBaseListingPage pages one graph's generations.
const staleBaseListingPage = 512

// staleBaseScan answers, for one idle pass, whether a checkout's routed layers
// stand on a committed base the retention window no longer keeps.
type staleBaseScan struct {
	l      *CheckoutLifecycle
	graphs map[string]staleGraphBases
}

type staleGraphBases struct {
	byID     map[int64]store_sqlite.ViewGeneration
	retained map[int64]StoredCopyReason
}

// holds reports whether commitID's chain ends on a replaced base of graphID
// past the window. Every failed read answers no.
func (s *staleBaseScan) holds(ctx context.Context, graphID string, commitID int64) bool {
	if s == nil || graphID == "" || commitID <= 0 {
		return false
	}
	bases, ok := s.graph(ctx, graphID)
	if !ok {
		return false
	}
	anchored := false
	for id, depth := commitID, 0; id > 0 && depth < maxDedicatedChainAncestry; depth++ {
		row, found := bases.byID[id]
		if !found || !servableGeneration(row.State) {
			return false
		}
		if !anchored && dedicatedBaseGenerationRow(row) {
			if bases.retained[id] != "" {
				return false
			}
			anchored = true
		}
		if row.BaseGenerationID == 0 {
			return anchored
		}
		id = row.BaseGenerationID
	}
	return false
}

// graph reads one graph's bases and what the retirement sweep retains of them,
// once per pass.
func (s *staleBaseScan) graph(ctx context.Context, graphID string) (staleGraphBases, bool) {
	if bases, read := s.graphs[graphID]; read {
		return bases, bases.byID != nil
	}
	if s.graphs == nil {
		s.graphs = map[string]staleGraphBases{}
	}
	s.graphs[graphID] = staleGraphBases{}
	head, found, err := s.l.catalog.GetDedicatedBaseRetention(ctx, graphID)
	if err != nil || !found || head.ActiveGenerationID <= 0 {
		return staleGraphBases{}, false
	}
	bases := staleGraphBases{byID: map[int64]store_sqlite.ViewGeneration{}}
	var rows []store_sqlite.ViewGeneration
	for before := int64(0); ; {
		page, err := s.l.catalog.ListViewGenerations(ctx, store_sqlite.ViewGenerationFilter{
			GraphID:            graphID,
			OwnerKind:          checkoutLayerOwnerKind,
			BeforeGenerationID: before,
			Limit:              staleBaseListingPage,
		})
		if err != nil {
			return staleGraphBases{}, false
		}
		for _, row := range page {
			if dedicatedBaseGenerationRow(row) {
				rows = append(rows, row)
			} else if row.GenerationKind != CommitLayerGenerationKind {
				continue
			}
			bases.byID[row.GenerationID] = row
		}
		if len(page) < staleBaseListingPage {
			break
		}
		before = page[len(page)-1].GenerationID
	}
	// The listing is newest first. If the pointer moved past it, decide on
	// the next pass rather than withdrawing a route on incomplete evidence.
	var complete bool
	bases.retained, complete = s.l.retainReplacedChains(head, rows, bases.byID)
	if !complete {
		return staleGraphBases{}, false
	}
	s.graphs[graphID] = bases
	return bases, true
}
