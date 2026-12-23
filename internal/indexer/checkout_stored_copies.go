package indexer

import (
	"context"
	"sort"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// StoredCopyReason is why the store still holds a full copy of a repository.
type StoredCopyReason string

const (
	// StoredCopyActive is the base the repository's worktrees compose over.
	StoredCopyActive StoredCopyReason = "active"
	// StoredCopyRetention is a replaced base the retention window keeps, so a
	// revert can take it back.
	StoredCopyRetention StoredCopyReason = "retention_window"
	// StoredCopyWorktree is a replaced base past the window that a worktree's
	// routed view still stands on.
	StoredCopyWorktree StoredCopyReason = "worktree"
	// StoredCopyRefView is the same for a named view of committed state.
	StoredCopyRefView StoredCopyReason = "ref_view"
	// StoredCopyBuilding is a base being built or published.
	StoredCopyBuilding StoredCopyReason = "building"
	// StoredCopyRetired is a base nothing above keeps: cleanup is owed or
	// running. A reader or an unrouted layer may still delay it.
	StoredCopyRetired StoredCopyReason = "retired"
)

// RepositoryStoredCopies is what the store holds for one repository.
type RepositoryStoredCopies struct {
	// Repo is empty when the graph was deleted and no indexed repository
	// matches it: its copies are waiting for cleanup. It is empty too for
	// contractAnalysisStored, the workspace-wide analysis results.
	Repo    string
	GraphID string
	// LiveCorpus is generation zero's share, nil when it holds nothing for the
	// repository. Its counts are those the indexer last recorded.
	LiveCorpus *store_sqlite.BaseCorpusCost
	// Copies are the full copies beside generation zero, newest first.
	Copies []StoredCopy
	// Layers counts the other generations of the repository: deltas on a
	// copy, worktree layers, analysis results.
	Layers int
	// LayersCost sums the layers whose counts are known, LayersUnknown counts
	// the rest.
	LayersCost    store_sqlite.BaseCorpusCost
	LayersUnknown int
}

// StoredCopy is one full copy and why it is kept.
type StoredCopy struct {
	GenerationID int64
	State        store_sqlite.ViewGenerationState
	Reason       StoredCopyReason
	// Worktrees and RefViews hold a replaced copy. They are listed beside the
	// retention window too, since they keep the copy once the window moves on.
	Worktrees []StoredCopyWorktreeHolder
	RefViews  []string
	// Cost is nil when the row counters could not answer.
	Cost *store_sqlite.BaseCorpusCost
}

// contractAnalysisStored is the generation kind of contract analysis results,
// and the GraphID of the one entry that sums them.
const contractAnalysisStored = "contract_analysis"

// StoredCopyWorktreeHolder names a worktree whose routed view stands on a copy.
type StoredCopyWorktreeHolder struct {
	CheckoutID string
	RootPath   string
	// Dormant reports no running build loop: the worktree is parked, or has
	// not been used since the daemon started.
	Dormant bool
}

// storedCopiesInput is what the views census has already listed. Holders must
// be read before generations, so what they name is in the listing.
type storedCopiesInput struct {
	graphs      []store_sqlite.DedicatedGraph
	checkouts   map[string]store_sqlite.Checkout
	routes      map[string]int64 // checkout -> commit generation, dormant ones included
	refViews    []store_sqlite.RefView
	generations []store_sqlite.ViewGeneration
}

// storedCopies explains every full copy of every repository.
//
// It decides with the retirement sweep's own chain walk and window, so status
// names the reason the sweep acts on. The rows come from the maintained
// counters by primary key; nothing here grows with the corpus.
func (l *CheckoutLifecycle) storedCopies(ctx context.Context, in storedCopiesInput) ([]RepositoryStoredCopies, error) {
	corpus, err := l.catalog.BaseCorpusCosts(ctx)
	if err != nil {
		return nil, err
	}
	repos := map[string]*RepositoryStoredCopies{} // by graph id
	for prefix, cost := range corpus {
		repo := &RepositoryStoredCopies{Repo: prefix, GraphID: GraphIDFor(prefix)}
		if cost.Nodes > 0 || cost.Edges > 0 {
			repo.LiveCorpus = &cost
		}
		repos[repo.GraphID] = repo
	}
	active := map[string]int64{}
	for _, graph := range in.graphs {
		active[graph.GraphID] = graph.ActiveGenerationID
		if repo := repos[graph.GraphID]; repo != nil {
			repo.Repo = graph.RepoPrefix
		} else {
			repos[graph.GraphID] = &RepositoryStoredCopies{Repo: graph.RepoPrefix, GraphID: graph.GraphID}
		}
	}

	byID := make(map[int64]store_sqlite.ViewGeneration, len(in.generations))
	ids := make([]int64, 0, len(in.generations))
	bases := map[string][]store_sqlite.ViewGeneration{}
	for _, row := range in.generations {
		byID[row.GenerationID] = row
		ids = append(ids, row.GenerationID)
		if dedicatedBaseGenerationRow(row) {
			bases[row.GraphID] = append(bases[row.GraphID], row)
		}
	}
	costs, err := l.catalog.GenerationPayloadCosts(ctx, ids)
	if err != nil {
		// The reasons are still true without the sizes.
		costs.Costs = nil
		l.logger.Debug("checkout lifecycle: stored copy sizes unavailable", zap.Error(err))
	}
	worktrees, refViews := l.storedCopyHolders(in, byID)

	kept := map[int64]StoredCopyReason{}
	for graphID, rows := range bases {
		// Newest first, as the sweep walks them.
		sort.Slice(rows, func(i, j int) bool { return rows[i].GenerationID > rows[j].GenerationID })
		activeID, found := active[graphID]
		window := l.supersededChainRetentionWindow()
		if !found {
			window = 0
		}
		retained := map[int64]struct{}{}
		l.walkDedicatedChain(ctx, activeID, byID, retained)
		for id := range retained {
			kept[id] = StoredCopyActive
		}
		l.retainReplacedChains(ctx, activeID, rows, window, byID, retained)
		for id := range retained {
			if _, isActive := kept[id]; !isActive {
				kept[id] = StoredCopyRetention
			}
		}
	}

	abandonedBefore := l.clock().Add(-abandonedBuildingGrace).Unix()
	for _, row := range in.generations {
		if row.GraphID == "" {
			continue
		}
		graphID := row.GraphID
		if row.GenerationKind == contractAnalysisStored {
			// Each analysis has a graph id of its own.
			graphID = contractAnalysisStored
		}
		repo := repos[graphID]
		if repo == nil {
			repo = &RepositoryStoredCopies{GraphID: graphID}
			repos[graphID] = repo
		}
		var cost *store_sqlite.BaseCorpusCost
		if c, read := costs.Costs[row.GenerationID]; read && c.Accounting == store_sqlite.PayloadCostKnown {
			cost = &store_sqlite.BaseCorpusCost{Nodes: c.Nodes, Edges: c.Edges, IndexedBytesEstimate: c.IndexedBytesEstimate}
		}
		if !dedicatedBaseGenerationRow(row) || row.BaseGenerationID != 0 {
			repo.Layers++
			if cost == nil {
				repo.LayersUnknown++
				continue
			}
			repo.LayersCost.Nodes += cost.Nodes
			repo.LayersCost.Edges += cost.Edges
			repo.LayersCost.IndexedBytesEstimate += cost.IndexedBytesEstimate
			continue
		}
		copied := StoredCopy{GenerationID: row.GenerationID, State: row.State, Cost: cost, Reason: kept[row.GenerationID]}
		if copied.Reason != StoredCopyActive {
			copied.Worktrees, copied.RefViews = worktrees[row.GenerationID], refViews[row.GenerationID]
		}
		switch {
		case row.State == store_sqlite.ViewGenerationRetiring || row.State == store_sqlite.ViewGenerationFailed:
			// The sweep finishes these whatever still reaches them.
			copied.Reason = StoredCopyRetired
		case copied.Reason != "":
		case len(copied.Worktrees) > 0:
			copied.Reason = StoredCopyWorktree
		case len(copied.RefViews) > 0:
			copied.Reason = StoredCopyRefView
		case row.State == store_sqlite.ViewGenerationBuilding && !l.isAbandonedBuildingGeneration(row, abandonedBefore),
			l.store != nil && l.store.PayloadBuildFlightActive(row.GenerationID):
			copied.Reason = StoredCopyBuilding
		default:
			copied.Reason = StoredCopyRetired
		}
		repo.Copies = append(repo.Copies, copied)
	}

	out := make([]RepositoryStoredCopies, 0, len(repos))
	for _, repo := range repos {
		if repo.LiveCorpus == nil && len(repo.Copies) == 0 && repo.Layers == 0 {
			continue
		}
		sort.Slice(repo.Copies, func(i, j int) bool { return repo.Copies[i].GenerationID > repo.Copies[j].GenerationID })
		out = append(out, *repo)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Repo != out[j].Repo {
			return out[i].Repo < out[j].Repo
		}
		return out[i].GraphID < out[j].GraphID
	})
	return out, nil
}

// storedCopyHolders maps each full copy to the worktrees and ref views whose
// routed chain ends on it.
func (l *CheckoutLifecycle) storedCopyHolders(
	in storedCopiesInput, byID map[int64]store_sqlite.ViewGeneration,
) (worktrees map[int64][]StoredCopyWorktreeHolder, refViews map[int64][]string) {
	rootOf := func(id int64) int64 {
		for depth := 0; depth < maxDedicatedChainAncestry; depth++ {
			row, listed := byID[id]
			if !listed {
				return 0
			}
			if row.BaseGenerationID == 0 {
				return id
			}
			id = row.BaseGenerationID
		}
		return 0
	}
	l.coordMu.Lock()
	live := make(map[string]struct{}, len(l.coordinators))
	for checkoutID, coordinator := range l.coordinators {
		if coordinator != nil {
			live[checkoutID] = struct{}{}
		}
	}
	l.coordMu.Unlock()

	worktrees = map[int64][]StoredCopyWorktreeHolder{}
	for checkoutID, commit := range in.routes {
		root := rootOf(commit)
		if root == 0 {
			continue
		}
		_, running := live[checkoutID]
		worktrees[root] = append(worktrees[root], StoredCopyWorktreeHolder{
			CheckoutID: checkoutID, RootPath: in.checkouts[checkoutID].RootPath, Dormant: !running,
		})
	}
	for _, holders := range worktrees {
		sort.Slice(holders, func(i, j int) bool {
			if holders[i].RootPath != holders[j].RootPath {
				return holders[i].RootPath < holders[j].RootPath
			}
			return holders[i].CheckoutID < holders[j].CheckoutID
		})
	}
	refViews = map[int64][]string{}
	for _, view := range in.refViews {
		if root := rootOf(view.ActiveGenerationID); root != 0 {
			refViews[root] = append(refViews[root], view.SelectorValue)
		}
	}
	for _, names := range refViews {
		sort.Strings(names)
	}
	return worktrees, refViews
}
