package indexer

import (
	"context"
	"sort"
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
	retained map[int64]struct{}
}

// holds reports whether commitID's chain ends on a replaced base of graphID
// past the window. Every failed read answers no.
func (s *staleBaseScan) holds(ctx context.Context, graphID string, commitID int64) bool {
	if s == nil || graphID == "" {
		return false
	}
	for id, depth := commitID, 0; id > 0 && depth < maxDedicatedChainAncestry; depth++ {
		row, found, err := s.l.catalog.GetViewGeneration(ctx, id)
		if err != nil || !found {
			return false
		}
		if dedicatedBaseGenerationRow(row) {
			if row.GraphID != graphID {
				return false
			}
			bases, ok := s.graph(ctx, graphID)
			if !ok {
				return false
			}
			_, listed := bases.byID[row.GenerationID]
			_, keep := bases.retained[row.GenerationID]
			return listed && !keep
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
	graph, found, err := s.l.catalog.GetDedicatedGraph(ctx, graphID)
	if err != nil || !found || graph.ActiveGenerationID <= 0 {
		return staleGraphBases{}, false
	}
	bases := staleGraphBases{byID: map[int64]store_sqlite.ViewGeneration{}, retained: map[int64]struct{}{}}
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
				bases.byID[row.GenerationID] = row
			}
		}
		if len(page) < staleBaseListingPage {
			break
		}
		before = page[len(page)-1].GenerationID
	}
	// The pointer moved past the listing: decide on the next pass.
	if _, listed := bases.byID[graph.ActiveGenerationID]; !listed {
		return staleGraphBases{}, false
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].GenerationID > rows[j].GenerationID })
	s.l.walkDedicatedChain(ctx, graph.ActiveGenerationID, bases.byID, bases.retained)
	s.l.retainReplacedChains(ctx, graph.ActiveGenerationID, rows,
		s.l.supersededChainRetentionWindow(), bases.byID, bases.retained)
	s.graphs[graphID] = bases
	return bases, true
}
