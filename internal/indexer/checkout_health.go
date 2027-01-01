package indexer

import (
	"context"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// The view lifecycle's health rollup.
//
// FamiliesOverview is the administrative picture: every family, every checkout,
// every route and every ref view, with their ids and their clocks. It is what a
// person reads when they are looking at one worktree.
//
// This is the other question — how many of each thing exist and what state they
// are in — and it is deliberately a different shape. It carries no ids at all,
// so it is small enough to ride on every daemon status poll, and it is exactly
// the four operational questions in aggregate: how many views exist, how many
// are stuck part-built, how many checkouts are inside a grace window, and how
// many generations are still being held open.

// ViewsHealth is the compact view-lifecycle census.
//
// Every map is keyed by a lifecycle state, so the key vocabulary is the
// catalog's own and cannot grow with the workload. Counters carries the
// view-lifecycle metric registry's non-zero series and the installed idle
// producer's explicit deferred zero, which is where the rates behind these
// levels live.
type ViewsHealth struct {
	// Families is how many checkout families the catalog holds.
	Families int `json:"families"`
	// Checkouts counts working copies by lifecycle state.
	Checkouts map[string]int `json:"checkouts,omitempty"`
	// Coordinators is how many checkout build loops this process runs.
	Coordinators int `json:"coordinators"`
	// Generations counts payload generations by state — the direct answer to
	// "how much derived payload is this store holding, and why".
	Generations map[string]int `json:"generations,omitempty"`
	// Leases is how many generations live views currently pin. A generation
	// under a lease cannot be retired, so a lease count that does not fall is
	// the reason a retiring generation is still there.
	Leases int `json:"leases"`
	// RefViews counts named views of committed state by state.
	RefViews map[string]int `json:"ref_views,omitempty"`
	// CoordinatorStartFailures is the one part of this census that is not a
	// count, and it is here because the count beside it cannot be read without
	// it: Coordinators is how many build loops run, and a census that says
	// "three checkouts, one loop" states a problem it cannot explain.
	//
	// Every path that starts a coordinator is a background reconciliation with
	// no caller to fail, so a checkout whose loop could not be built has no
	// view and — without this — no stated reason anywhere a person looks. The
	// entries are bounded by the number of checkouts that have no loop and
	// have been tried, each one is retracted the moment a loop is installed,
	// and the ordinary answer is the empty one, which is why it is omitted
	// rather than rendered as an empty list.
	CoordinatorStartFailures []CoordinatorStartFailure `json:"coordinator_start_failures,omitempty"`
	// StorageFailures is the other entry here that is not a count, and it is
	// here for the same reason: Generations says how much derived payload this
	// store is holding and in what state, and a generation that is stuck in
	// retiring because the volume is full states a problem the count cannot
	// explain.
	//
	// Retirement is a background pass with no caller to fail — the coordinator
	// backlog and the lifecycle's owed set retry it forever — so a store that
	// cannot delete anything looks, from every count beside this, exactly like
	// a store that has nothing to delete. The reasons are bounded (one per
	// generation whose maintenance last failed, and the ordinary answer is
	// none), path-free, and each one is retracted at the start of the next
	// attempt on the same generation.
	//
	// The daemon's status payload does not carry them yet, and that is the
	// last hop rather than a property of this field: cmd/gortex's
	// viewsStatusFromHealth is a field-by-field projection with no line for
	// this one, and internal/daemon's ViewsStatus has no field to receive it.
	// Both are exactly what CoordinatorStartFailures above already has — it
	// reached the wire by adding a daemon-side mirror plus one projection line
	// — and both files belong to the daemon lane rather than to this one.
	StorageFailures []store_sqlite.StorageFailure `json:"storage_failures,omitempty"`
	// PublicationStalls names the checkouts whose latest cycles published
	// nothing (CheckoutPublicationStall): consecutive_nonpublishing_cycles,
	// last_publication_age_s, stall_reason and change_set_size. A checkout
	// whose route keeps up is absent, so the ordinary answer is empty.
	PublicationStalls []CheckoutPublicationStall `json:"publication_stalls,omitempty"`
	// RetirementBacklog is the deferred retirement sweep's outstanding work
	// (checkout_deferred_retirement_backlog.go); nil when nothing is owed,
	// parked, retiring, failed or abandoned-building.
	RetirementBacklog *RetirementBacklog `json:"retirement_backlog,omitempty"`
	// StoredCopies is, per repository, the full copies the store holds and why
	// (checkout_stored_copies.go). Status renders it in its storage section.
	// A repository whose active chain could not be verified is omitted.
	StoredCopies []RepositoryStoredCopies `json:"-"`
	// LiveCorpus is all of generation zero by its maintained counters, nil
	// while they are not seeded. It exceeds the sum of the repositories'
	// shares by what was added after they were indexed.
	LiveCorpus *store_sqlite.BaseCorpusCost `json:"-"`
	// Counters is the view-lifecycle metric registry, flattened: series key to
	// value. The registered idle producer's deferred count and observed
	// reader-pool gauges preserve zero, which reports their availability.
	Counters map[string]int64 `json:"counters,omitempty"`
}

// ViewsHealth counts what the view lifecycle currently holds.
//
// It is four catalog listings and a lease read — bounded by the number of
// families, graphs and generations rather than by corpus size — so it is
// cheap enough for a status payload. A listing that fails aborts the census
// and surfaces the error rather than leaving that part at zero: in a census
// a zero is a fact, so a partly-read one would report "no ref views exist"
// where the truth is "the ref views could not be counted". The caller drops
// the whole block on an error, which reads as "not available" instead.
func (l *CheckoutLifecycle) ViewsHealth(ctx context.Context) (ViewsHealth, error) {
	metrics := viewmetrics.Read()
	if l != nil && l.catalog != nil {
		metrics.Gauges[viewmetrics.CheckoutSearcherParkedBytes] = l.parkedCheckoutTextBytes()
	}
	// Counted at read time from atomics, so a 1 s sampler sees the level
	// the searcher limits act on rather than the last pass's.
	metrics.Gauges[viewmetrics.CheckoutSearchers] = l.checkoutSearcherCount()
	if l != nil && l.store != nil {
		l.store.AppendReaderPoolMetrics(&metrics)
	}
	out := ViewsHealth{Counters: metrics.Flat()}
	// The daemon registers this exact series when its idle producer installs.
	// Preserve an explicit zero from that same snapshot; an absent producer
	// stays absent, and the generic flat registry keeps its sparse contract.
	const idleDeferred = viewmetrics.ContractLinkedJobsTotal + "{policy=" + viewmetrics.ContractLinkedIdle + ",event=" + viewmetrics.ContractLinkedDeferred + "}"
	if count, registered := metrics.Counters[idleDeferred]; registered {
		out.Counters[idleDeferred] = count
	}
	// A running coordinator registers its WAL refresh series at zero, so
	// status can say no refresh was refused rather than omit the series.
	for _, event := range [...]string{viewmetrics.RefreshWALRefused, viewmetrics.RefreshWALRetry} {
		key := viewmetrics.CheckoutRefreshWALTotal + "{event=" + event + "}"
		if count, registered := metrics.Counters[key]; registered {
			out.Counters[key] = count
		}
	}
	// A sampled idle pool has a known level even in the sparse status map.
	for _, key := range [...]string{
		"store_reader_inuse{pool=interactive}",
		"store_reader_inuse{pool=background}",
		"store_reader_inuse{pool=catalog}",
	} {
		if inUse, observed := metrics.Gauges[key]; observed && inUse == 0 {
			out.Counters[key] = 0
		}
	}
	if l == nil || l.catalog == nil {
		return out, errNoCatalog
	}
	out.Coordinators = l.liveCoordinators("")
	// Read beside the coordinator count, from the same in-process state and
	// under no catalog read at all: the reasons are what makes that count
	// legible, so a census that carries one and not the other is the defect.
	out.CoordinatorStartFailures = l.CoordinatorStartFailures()
	// Read from the same in-process state and under no catalog read either.
	// The store is what the retirement sweep reports its refusals to, and a
	// census that counts retiring generations without saying why they are
	// still there is the same defect the start failures fixed one field up.
	if l.store != nil {
		out.StorageFailures = l.store.StorageFailures()
	}
	out.PublicationStalls = l.PublicationStalls()
	out.Leases = l.leases.Held()

	families, err := l.catalog.ListRepositoryFamilies(ctx)
	if err != nil {
		return out, err
	}
	out.Families = len(families)
	out.Checkouts = map[string]int{}
	out.RefViews = map[string]int{}
	held := storedCopiesInput{checkouts: map[string]store_sqlite.Checkout{}, routes: map[string]int64{}}
	var heldErr error
	for _, family := range families {
		checkouts, err := l.catalog.ListCheckouts(ctx, family.FamilyID)
		if err != nil {
			return out, err
		}
		for _, checkout := range checkouts {
			out.Checkouts[string(checkout.State)]++
			held.checkouts[checkout.CheckoutID] = checkout
		}
		routes, err := l.catalog.FamilyCommitRoutes(ctx, family.FamilyID)
		if err != nil {
			heldErr = err
		}
		for checkoutID, commit := range routes {
			held.routes[checkoutID] = commit
		}
		graphs, err := l.catalog.ListDedicatedGraphs(ctx, family.FamilyID)
		if err != nil {
			return out, err
		}
		held.graphs = append(held.graphs, graphs...)
		for _, dedicated := range graphs {
			views, err := l.catalog.ListRefViews(ctx, dedicated.GraphID)
			if err != nil {
				return out, err
			}
			for _, view := range views {
				out.RefViews[string(view.State)]++
			}
			held.refViews = append(held.refViews, views...)
		}
	}

	// Read pointers before the newest-first listing. A base published after
	// its first page would otherwise point outside the inventory we just read.
	if heldErr == nil {
		held.heads, heldErr = l.catalog.ListDedicatedBaseRetentions(ctx)
	}
	generations, err := l.listAllViewGenerations(ctx)
	if err != nil {
		return out, err
	}
	out.Generations = map[string]int{}
	for _, generation := range generations {
		out.Generations[string(generation.State)]++
	}
	if backlog := l.retirementBacklogFrom(ctx, generations, l.clock()); !backlog.Empty() {
		out.RetirementBacklog = &backlog
	}
	held.generations = generations
	if heldErr == nil {
		out.StoredCopies, heldErr = l.storedCopies(ctx, held)
	}
	if total, known, err := l.catalog.BaseCorpusTotal(ctx); err == nil && known {
		out.LiveCorpus = &total
	}
	if heldErr != nil {
		l.logger.Debug("checkout lifecycle: stored copies unavailable", zap.Error(heldErr))
	}
	return out, nil
}
