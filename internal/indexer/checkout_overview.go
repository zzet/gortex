package indexer

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/reconcile"
)

// The administrative read model.
//
// Every administrative surface — the listing tool, the CLI verb, the previews
// the destructive flows render — asks the same question: what does the catalog
// currently say about this daemon's families, their corpora, their checkouts
// and the views over them. Answering it once here is what keeps the CLI and
// the tool surface from drifting into two different pictures of one catalog.
//
// The overview reports what the catalog holds and what this process is
// running. It probes no filesystem: a state is what the last reconciliation
// wrote, and taking a fresh sample is the force-reconcile verb's job. So a
// checkout whose root has been unplugged reads exactly as the reconciler last
// left it, deadlines included, rather than as whatever a stat happens to say
// the moment somebody runs a listing.

// FamiliesOverview is every family the catalog holds.
type FamiliesOverview struct {
	Families []FamilyOverview `json:"families"`
}

// FamilyOverview is one repository family and everything hanging off it.
type FamilyOverview struct {
	FamilyID      string `json:"family_id"`
	CommonDir     string `json:"common_dir"`
	DisplayRemote string `json:"display_remote,omitempty"`
	State         string `json:"state"`
	// PrimaryEpoch is the family's compare-and-set token. A caller that
	// previews a primary move and then confirms it carries this value.
	PrimaryEpoch int64 `json:"primary_epoch"`
	CreatedAt    int64 `json:"created_at,omitempty"`
	LastSeen     int64 `json:"last_seen,omitempty"`
	// PrimaryGraphID / PrimaryRepoPrefix name the family's base corpus,
	// empty when the family has none or PrimaryInOtherWorkspace is set.
	PrimaryGraphID    string `json:"primary_graph_id,omitempty"`
	PrimaryRepoPrefix string `json:"primary_repo_prefix,omitempty"`
	// PrimaryInOtherWorkspace reports that the family has a primary corpus
	// which the caller's workspace may not see, so it is not named here.
	PrimaryInOtherWorkspace bool `json:"primary_in_other_workspace,omitempty"`
	// DefaultBranch is the family's default branch ("main"): the bare
	// repository's HEAD, else origin/HEAD. PrimaryBranch is the branch the
	// primary corpus's own checkout has checked out. PrimaryOffDefaultBranch
	// reports a primary on another branch, so every automatic checkout
	// composes over that branch's corpus; `gortex repos set-primary` moves it.
	// All three are empty when the family has no primary or no known default.
	DefaultBranch           string `json:"default_branch,omitempty"`
	PrimaryBranch           string `json:"primary_branch,omitempty"`
	PrimaryOffDefaultBranch bool   `json:"primary_off_default_branch,omitempty"`

	Graphs    []GraphOverview    `json:"graphs,omitempty"`
	Checkouts []CheckoutOverview `json:"checkouts,omitempty"`
	RefViews  []RefViewOverview  `json:"ref_views,omitempty"`
}

// GraphOverview is one dedicated graph of a family.
type GraphOverview struct {
	GraphID            string `json:"graph_id"`
	RepoPrefix         string `json:"repo_prefix"`
	OwnerCheckoutID    string `json:"owner_checkout_id,omitempty"`
	IsPrimary          bool   `json:"is_primary"`
	State              string `json:"state"`
	ActiveGenerationID int64  `json:"active_generation_id,omitempty"`
	// Served reports that this process holds an indexer for the prefix, so
	// something can actually be composed over the corpus.
	Served bool `json:"served"`
}

// CheckoutOverview is one working copy as the catalog describes it.
type CheckoutOverview struct {
	CheckoutID  string `json:"checkout_id"`
	Incarnation string `json:"incarnation"`
	AdminName   string `json:"admin_name"`
	RootPath    string `json:"root_path"`
	GitDir      string `json:"git_dir,omitempty"`

	State         string `json:"state"`
	DesiredMode   string `json:"desired_mode"`
	EffectiveMode string `json:"effective_mode"`
	Locked        bool   `json:"locked,omitempty"`
	Prunable      bool   `json:"prunable,omitempty"`

	HeadRef    string `json:"head_ref,omitempty"`
	HeadCommit string `json:"head_commit,omitempty"`
	HeadTree   string `json:"head_tree,omitempty"`

	// Availability and Removal are the two clocks the reconciler runs, each
	// with the deadline it expires at.
	Availability ClockOverview `json:"availability"`
	Removal      ClockOverview `json:"removal"`

	LastAccessible int64  `json:"last_accessible,omitempty"`
	LastSeen       int64  `json:"last_seen,omitempty"`
	LastError      string `json:"last_error,omitempty"`

	// Evidence is the filesystem sample a removal is judged against.
	Evidence EvidenceOverview `json:"evidence"`

	// GraphID is the dedicated graph this checkout owns, empty for one served
	// through the family's automatic lane.
	GraphID string `json:"graph_id,omitempty"`
	// Route is where the checkout's queries land, present only for a routed
	// automatic checkout.
	Route *RouteOverview `json:"route,omitempty"`
	// CoordinatorLive reports that this process is running the build loop for
	// the checkout.
	CoordinatorLive bool `json:"coordinator_live"`
	// Intents names the active tracking-intent sources.
	Intents []string `json:"intents,omitempty"`
	// IntentDetails carries the provenance of each active intent: its id and
	// when it was created. Intents above stays the source-kind list every
	// existing consumer reads, so this is additive. A caller that has to tell
	// a configured repo from one the daemon wrote for itself needs the
	// intent's UUIDv7 timestamp, which the source kind alone cannot carry.
	IntentDetails []IntentOverview `json:"intent_details,omitempty"`
	// Transition is the in-flight mode change, empty when the slot is free.
	Transition string `json:"transition,omitempty"`
	// LatestViewBuild is the newest view generation recorded for this checkout,
	// populated on targeted single-checkout lookups (checkout_id or path).
	LatestViewBuild *ViewBuildOverview `json:"latest_view_build,omitempty"`
}

// ViewBuildOverview summarizes the newest view generation recorded for a checkout.
type ViewBuildOverview struct {
	GenerationID     int64  `json:"generation_id"`
	GraphID          string `json:"graph_id,omitempty"`
	OwnerKind        string `json:"owner_kind,omitempty"`
	GenerationKind   string `json:"generation_kind"`
	BaseGenerationID int64  `json:"base_generation_id,omitempty"`
	TreeOID          string `json:"tree_oid,omitempty"`
	State            string `json:"state"`
	CoveredFiles     int64  `json:"covered_files,omitempty"`
	AffectedFiles    int64  `json:"affected_files,omitempty"`
	Completeness     string `json:"completeness,omitempty"`
	CreatedAt        int64  `json:"created_at,omitempty"`
	PublishedAt      int64  `json:"published_at,omitempty"`
	Error            string `json:"error,omitempty"`
}

// IntentOverview is one active tracking intent as the catalog records it.
// IntentID is a UUIDv7, so its embedded timestamp is when the intent was
// minted — the same clock that dates the checkout row through CheckoutID.
type IntentOverview struct {
	IntentID   string `json:"intent_id"`
	SourceKind string `json:"source_kind"`
	CreatedAt  int64  `json:"created_at,omitempty"`
}

// ClockOverview is one of the reconciler's clocks: when it started and when it
// expires. Both are zero while the clock is not running.
type ClockOverview struct {
	StartedAt int64 `json:"started_at,omitempty"`
	Deadline  int64 `json:"deadline,omitempty"`
	// Evidence explains a running removal clock; empty on the availability
	// clock, which needs no evidence beyond the path not answering.
	Evidence string `json:"evidence,omitempty"`
	Running  bool   `json:"running"`
}

// EvidenceOverview summarises the stored path sample.
type EvidenceOverview struct {
	Present                     bool   `json:"present"`
	RootPathIdentity            string `json:"root_path_identity,omitempty"`
	RootVolumeKind              string `json:"root_volume_kind,omitempty"`
	NearestExistingAncestorPath string `json:"nearest_existing_ancestor_path,omitempty"`
	SampledAt                   int64  `json:"sampled_at,omitempty"`
	SampleGeneration            int64  `json:"sample_generation,omitempty"`
}

// RouteOverview is one checkout's route row.
type RouteOverview struct {
	GraphID            string `json:"graph_id"`
	CommitGenerationID int64  `json:"commit_generation_id,omitempty"`
	DirtyGenerationID  int64  `json:"dirty_generation_id,omitempty"`
	RouteEpoch         int64  `json:"route_epoch"`
	State              string `json:"state"`
	// Ready reports that the route can serve a composed view: active, with
	// both generation slots filled.
	Ready bool `json:"ready"`
}

// RefViewOverview is one named view of a graph.
type RefViewOverview struct {
	RefViewID     string `json:"ref_view_id"`
	GraphID       string `json:"graph_id"`
	SelectorKind  string `json:"selector_kind"`
	SelectorValue string `json:"selector_value"`
	State         string `json:"state"`

	ActiveGenerationID int64  `json:"active_generation_id,omitempty"`
	ActiveRef          string `json:"active_ref,omitempty"`
	ActiveCommit       string `json:"active_commit,omitempty"`
	ActiveTree         string `json:"active_tree,omitempty"`
	DesiredRef         string `json:"desired_ref,omitempty"`
	DesiredCommit      string `json:"desired_commit,omitempty"`
	DesiredTree        string `json:"desired_tree,omitempty"`

	LastResolved int64  `json:"last_resolved,omitempty"`
	LastSelected int64  `json:"last_selected,omitempty"`
	LastError    string `json:"last_error,omitempty"`
}

// FamiliesOverviewFilter narrows FamiliesOverviewFiltered to one family and/or
// one checkout. At most one of CheckoutID and Path may be set.
type FamiliesOverviewFilter struct {
	Family     string
	CheckoutID string
	Path       string
}

// FamiliesOverview reads the whole administrative picture out of the catalog.
//
// familyFilter narrows the answer to one family; an empty value takes every
// family the catalog holds. The filter accepts a family id, a repo prefix, a
// graph id or a path inside a tracked repository, so a caller can ask about
// "this checkout" without first having to learn its family's identifier.
func (l *CheckoutLifecycle) FamiliesOverview(ctx context.Context, familyFilter string) (FamiliesOverview, error) {
	return l.FamiliesOverviewFiltered(ctx, FamiliesOverviewFilter{Family: familyFilter})
}

// FamiliesOverviewFiltered reads the administrative picture narrowed by family
// and/or a single checkout selector (CheckoutID or Path). Targeted checkout
// lookups return only that checkout (without unrelated checkouts or ref views)
// and populate its LatestViewBuild.
func (l *CheckoutLifecycle) FamiliesOverviewFiltered(ctx context.Context, filter FamiliesOverviewFilter) (FamiliesOverview, error) {
	if l == nil {
		return FamiliesOverview{}, fmt.Errorf("indexer: checkout lifecycle is not wired")
	}
	if l.catalog == nil {
		return FamiliesOverview{}, errNoCatalog
	}
	if filter.CheckoutID != "" && filter.Path != "" {
		return FamiliesOverview{}, fmt.Errorf("%w: checkout_id and path are mutually exclusive", store_sqlite.ErrCatalogInvalidValue)
	}
	wanted := ""
	if filter.Family != "" {
		resolved, err := l.resolveFamilyID(ctx, filter.Family)
		if err != nil {
			return FamiliesOverview{}, err
		}
		wanted = resolved
	}

	if filter.CheckoutID != "" || filter.Path != "" {
		return l.singleCheckoutFamiliesOverview(ctx, wanted, filter)
	}

	families, err := l.catalog.ListRepositoryFamilies(ctx)
	if err != nil {
		return FamiliesOverview{}, err
	}
	out := FamiliesOverview{}
	for _, family := range families {
		if wanted != "" && family.FamilyID != wanted {
			continue
		}
		overview, err := l.familyOverview(ctx, family)
		if err != nil {
			return FamiliesOverview{}, err
		}
		out.Families = append(out.Families, overview)
	}
	return out, nil
}

func (l *CheckoutLifecycle) singleCheckoutFamiliesOverview(
	ctx context.Context, wantedFamilyID string, filter FamiliesOverviewFilter,
) (FamiliesOverview, error) {
	var (
		checkout store_sqlite.Checkout
		found    bool
		err      error
	)
	if filter.CheckoutID != "" {
		checkout, found, err = l.catalog.GetCheckout(ctx, filter.CheckoutID)
	} else {
		checkout, found, err = l.checkoutForPath(ctx, filter.Path)
	}
	if err != nil {
		return FamiliesOverview{}, err
	}
	if !found || (wantedFamilyID != "" && checkout.FamilyID != wantedFamilyID) {
		return FamiliesOverview{Families: make([]FamilyOverview, 0)}, nil
	}
	family, found, err := l.catalog.GetRepositoryFamily(ctx, checkout.FamilyID)
	if err != nil {
		return FamiliesOverview{}, err
	}
	if !found {
		return FamiliesOverview{Families: make([]FamilyOverview, 0)}, nil
	}
	overview, err := l.singleCheckoutFamilyOverview(ctx, family, checkout)
	if err != nil {
		return FamiliesOverview{}, err
	}
	return FamiliesOverview{Families: []FamilyOverview{overview}}, nil
}

func (l *CheckoutLifecycle) populateFamilyGraphs(
	ctx context.Context, family store_sqlite.RepositoryFamily, includeRefViews bool,
) (FamilyOverview, map[string]string, error) {
	out := FamilyOverview{
		FamilyID:      family.FamilyID,
		CommonDir:     family.CommonDirIdentity,
		DisplayRemote: family.DisplayRemote,
		State:         family.State,
		PrimaryEpoch:  family.PrimaryEpoch,
		CreatedAt:     family.CreatedAt,
		LastSeen:      family.LastSeen,
	}

	graphs, err := l.catalog.ListDedicatedGraphs(ctx, family.FamilyID)
	if err != nil {
		return out, nil, err
	}
	ownedBy := make(map[string]string, len(graphs))
	primaryOwner := ""
	for _, dedicated := range graphs {
		if dedicated.OwnerCheckoutID != "" {
			ownedBy[dedicated.OwnerCheckoutID] = dedicated.GraphID
		}
		if dedicated.IsPrimaryBase {
			out.PrimaryGraphID, out.PrimaryRepoPrefix = dedicated.GraphID, dedicated.RepoPrefix
			primaryOwner = dedicated.OwnerCheckoutID
		}
		out.Graphs = append(out.Graphs, GraphOverview{
			GraphID:            dedicated.GraphID,
			RepoPrefix:         dedicated.RepoPrefix,
			OwnerCheckoutID:    dedicated.OwnerCheckoutID,
			IsPrimary:          dedicated.IsPrimaryBase,
			State:              dedicated.State,
			ActiveGenerationID: dedicated.ActiveGenerationID,
			Served:             l.mi != nil && l.mi.GetMetadata(dedicated.RepoPrefix) != nil,
		})

		if !includeRefViews {
			continue
		}
		views, err := l.catalog.ListRefViews(ctx, dedicated.GraphID)
		if err != nil {
			return out, nil, err
		}
		for _, view := range views {
			out.RefViews = append(out.RefViews, refViewOverview(view))
		}
	}
	if err := l.describePrimaryBranch(ctx, family, primaryOwner, &out); err != nil {
		return out, nil, err
	}
	return out, ownedBy, nil
}

// familyOverview assembles one family's entry.
func (l *CheckoutLifecycle) familyOverview(
	ctx context.Context, family store_sqlite.RepositoryFamily,
) (FamilyOverview, error) {
	out, ownedBy, err := l.populateFamilyGraphs(ctx, family, true)
	if err != nil {
		return out, err
	}

	checkouts, err := l.catalog.ListCheckouts(ctx, family.FamilyID)
	if err != nil {
		return out, err
	}
	for _, checkout := range checkouts {
		entry, err := l.checkoutOverview(ctx, checkout, ownedBy[checkout.CheckoutID], false)
		if err != nil {
			return out, err
		}
		out.Checkouts = append(out.Checkouts, entry)
	}
	return out, nil
}

func (l *CheckoutLifecycle) singleCheckoutFamilyOverview(
	ctx context.Context, family store_sqlite.RepositoryFamily, checkout store_sqlite.Checkout,
) (FamilyOverview, error) {
	out, ownedBy, err := l.populateFamilyGraphs(ctx, family, false)
	if err != nil {
		return out, err
	}
	entry, err := l.checkoutOverview(ctx, checkout, ownedBy[checkout.CheckoutID], true)
	if err != nil {
		return out, err
	}
	out.Checkouts = []CheckoutOverview{entry}
	return out, nil
}

// checkoutOverview assembles one checkout's entry.
func (l *CheckoutLifecycle) checkoutOverview(
	ctx context.Context, checkout store_sqlite.Checkout, graphID string, includeLatestBuild bool,
) (CheckoutOverview, error) {
	out := CheckoutOverview{
		CheckoutID:      checkout.CheckoutID,
		Incarnation:     checkout.Incarnation,
		AdminName:       checkout.AdminName,
		RootPath:        checkout.RootPath,
		GitDir:          checkout.GitDir,
		State:           string(checkout.State),
		DesiredMode:     string(checkout.DesiredMode),
		EffectiveMode:   string(checkout.EffectiveMode),
		Locked:          checkout.Locked,
		Prunable:        checkout.Prunable,
		HeadRef:         checkout.HeadRef,
		HeadCommit:      checkout.HeadCommit,
		HeadTree:        checkout.HeadTree,
		LastAccessible:  checkout.LastAccessible,
		LastSeen:        checkout.LastSeen,
		LastError:       checkout.LastError,
		GraphID:         graphID,
		CoordinatorLive: l.hasCoordinator(checkout.CheckoutID),
		Availability: ClockOverview{
			StartedAt: checkout.UnavailableSince,
			Deadline:  checkout.AvailabilityDeadline,
			Running:   checkout.AvailabilityDeadline > 0,
		},
		Removal: ClockOverview{
			StartedAt: checkout.RemovalDetectedAt,
			Deadline:  checkout.RemovalDeadline,
			Evidence:  checkout.RemovalEvidence,
			Running:   checkout.RemovalDeadline > 0,
		},
	}

	evidence, present, err := l.catalog.GetCheckoutPathEvidence(ctx, checkout.CheckoutID)
	if err != nil {
		return out, err
	}
	out.Evidence = EvidenceOverview{Present: present}
	if present {
		out.Evidence.RootPathIdentity = evidence.RootPathIdentity
		out.Evidence.RootVolumeKind = evidence.RootVolumeKind
		out.Evidence.NearestExistingAncestorPath = evidence.NearestExistingAncestorPath
		out.Evidence.SampledAt = evidence.SampledAt
		out.Evidence.SampleGeneration = evidence.SampleGeneration
	}

	route, routed, err := l.catalog.GetCheckoutRoute(ctx, checkout.CheckoutID)
	if err != nil {
		return out, err
	}
	if routed {
		out.Route = routeOverviewOf(route)
	}

	intents, err := l.catalog.ListTrackingIntents(ctx, checkout.CheckoutID)
	if err != nil {
		return out, err
	}
	for _, intent := range intents {
		if intent.Active {
			out.Intents = append(out.Intents, string(intent.SourceKind))
			out.IntentDetails = append(out.IntentDetails, IntentOverview{
				IntentID:   intent.IntentID,
				SourceKind: string(intent.SourceKind),
				CreatedAt:  intent.CreatedAt,
			})
		}
	}

	transition, inFlight, err := l.catalog.GetIntentTransition(ctx, checkout.CheckoutID)
	if err != nil {
		return out, err
	}
	if inFlight {
		out.Transition = string(transition.State)
	}
	if includeLatestBuild {
		generations, err := l.catalog.ListViewGenerations(ctx, store_sqlite.ViewGenerationFilter{
			CheckoutID: checkout.CheckoutID,
			Limit:      1,
		})
		if err != nil {
			return out, err
		}
		if len(generations) > 0 {
			out.LatestViewBuild = viewBuildOverviewOf(generations[0])
		}
	}
	return out, nil
}

func viewBuildOverviewOf(g store_sqlite.ViewGeneration) *ViewBuildOverview {
	return &ViewBuildOverview{
		GenerationID:     g.GenerationID,
		GraphID:          g.GraphID,
		OwnerKind:        g.OwnerKind,
		GenerationKind:   g.GenerationKind,
		BaseGenerationID: g.BaseGenerationID,
		TreeOID:          g.TreeOID,
		State:            string(g.State),
		CoveredFiles:     g.CoveredFiles,
		AffectedFiles:    g.AffectedFiles,
		Completeness:     g.Completeness,
		CreatedAt:        g.CreatedAt,
		PublishedAt:      g.PublishedAt,
		Error:            g.Error,
	}
}

// routeOverviewOf projects one route row.
func routeOverviewOf(route store_sqlite.CheckoutRoute) *RouteOverview {
	return &RouteOverview{
		GraphID:            route.GraphID,
		CommitGenerationID: route.CommitGenerationID,
		DirtyGenerationID:  route.DirtyGenerationID,
		RouteEpoch:         route.RouteEpoch,
		State:              string(route.State),
		Ready:              graphview.RouteReady(route),
	}
}

// refViewOverview projects one ref-view row.
func refViewOverview(view store_sqlite.RefView) RefViewOverview {
	return RefViewOverview{
		RefViewID:          view.RefViewID,
		GraphID:            view.GraphID,
		SelectorKind:       view.SelectorKind,
		SelectorValue:      view.SelectorValue,
		State:              string(view.State),
		ActiveGenerationID: view.ActiveGenerationID,
		ActiveRef:          view.ActiveRef,
		ActiveCommit:       view.ActiveCommit,
		ActiveTree:         view.ActiveTree,
		DesiredRef:         view.DesiredRef,
		DesiredCommit:      view.DesiredCommit,
		DesiredTree:        view.DesiredTree,
		LastResolved:       view.LastResolved,
		LastSelected:       view.LastSelected,
		LastError:          view.LastError,
	}
}

// --- selector resolution ------------------------------------------------

// resolveFamilyID turns a family id, a graph id, a repo prefix or a path into
// the family it belongs to.
//
// The path branch is last and reads the checkout rows rather than the corpus,
// so a worktree that is served through the family's automatic lane — and
// therefore has no corpus of its own to resolve a prefix from — still names
// its family.
func (l *CheckoutLifecycle) resolveFamilyID(ctx context.Context, selector string) (string, error) {
	if _, found, err := l.catalog.GetRepositoryFamily(ctx, selector); err != nil {
		return "", err
	} else if found {
		return selector, nil
	}
	dedicated, graphErr := l.ResolveGraph(ctx, selector)
	if graphErr == nil {
		return dedicated.FamilyID, nil
	}
	checkout, found, err := l.checkoutForPath(ctx, selector)
	if err != nil {
		return "", err
	}
	if !found {
		return "", graphErr
	}
	return checkout.FamilyID, nil
}

// ResolveGraph resolves a graph id, a repo prefix, or a path inside a tracked
// repository to the dedicated graph that serves it.
//
// It is what lets every administrative surface take the selector a user
// actually has to hand — usually a directory — instead of an opaque graph
// identifier they would first have to look up.
func (l *CheckoutLifecycle) ResolveGraph(ctx context.Context, selector string) (store_sqlite.DedicatedGraph, error) {
	if l == nil || l.catalog == nil {
		return store_sqlite.DedicatedGraph{}, errNoCatalog
	}
	if selector == "" {
		return store_sqlite.DedicatedGraph{}, fmt.Errorf("%w: no target given", ErrCheckoutNotTracked)
	}
	if dedicated, found, err := l.catalog.GetDedicatedGraph(ctx, selector); err != nil {
		return store_sqlite.DedicatedGraph{}, err
	} else if found {
		return dedicated, nil
	}
	prefix := l.ResolvePrefix(selector)
	if prefix == "" {
		return store_sqlite.DedicatedGraph{}, fmt.Errorf("%w: %s", ErrCheckoutNotTracked, selector)
	}
	dedicated, found, err := l.catalog.GetDedicatedGraph(ctx, GraphIDFor(prefix))
	if err != nil {
		return store_sqlite.DedicatedGraph{}, err
	}
	if !found {
		return store_sqlite.DedicatedGraph{}, fmt.Errorf(
			"%w: corpus %s has no dedicated graph", ErrCheckoutNotTracked, prefix)
	}
	return dedicated, nil
}

// --- view binding -------------------------------------------------------

// ViewBinding explains which graph answers for one filesystem path, and why.
//
// It is the diagnostic behind "why is this worktree answering with the other
// one's code": the chain is walked in the same order the request path walks
// it, and the first step that cannot be taken is the reason the request falls
// through to the base corpus.
type ViewBinding struct {
	Path string `json:"path"`
	// Matched reports that the path lies inside a registered checkout.
	Matched bool `json:"matched"`

	FamilyID      string `json:"family_id,omitempty"`
	CheckoutID    string `json:"checkout_id,omitempty"`
	AdminName     string `json:"admin_name,omitempty"`
	RootPath      string `json:"root_path,omitempty"`
	CheckoutState string `json:"checkout_state,omitempty"`
	DesiredMode   string `json:"desired_mode,omitempty"`
	EffectiveMode string `json:"effective_mode,omitempty"`

	// GraphID / RepoPrefix name the corpus that answers.
	GraphID    string `json:"graph_id,omitempty"`
	RepoPrefix string `json:"repo_prefix,omitempty"`
	// PrimaryGraphID is the family's base corpus, which is what an automatic
	// checkout's layers compose over.
	PrimaryGraphID string `json:"primary_graph_id,omitempty"`

	Route           *RouteOverview `json:"route,omitempty"`
	CoordinatorLive bool           `json:"coordinator_live"`

	// LoadState and LoadReason report a configured repository that is still
	// loading or failed to load (empty once registered and ready).
	LoadState  string `json:"load_state,omitempty"`
	LoadReason string `json:"load_reason,omitempty"`

	// Composed reports that a composed checkout view answers rather than the
	// base corpus on its own.
	Composed bool `json:"composed"`
	// Reason explains why the checkout's view is pending or unavailable.
	Reason string `json:"reason,omitempty"`
	// Chain is the binding steps in the order they were walked.
	Chain []string `json:"chain"`
}

// ExplainView walks the binding chain for one filesystem path.
//
// The catalog describes what is published. For a live automatic checkout,
// existing coordinator evidence also indicates when the published route is
// behind. This does not start a build or take a working-tree sample.
func (l *CheckoutLifecycle) ExplainView(ctx context.Context, path string) (ViewBinding, error) {
	if l == nil {
		return ViewBinding{}, fmt.Errorf("indexer: checkout lifecycle is not wired")
	}
	if l.catalog == nil {
		return ViewBinding{}, errNoCatalog
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	out := ViewBinding{Path: abs}
	var pendingLoad RepoLoad
	hasPendingLoad := false
	if l.mi != nil {
		if rec, ok := l.mi.PendingRepoForPath(abs); ok && !rec.State.Ready() {
			pendingLoad, hasPendingLoad = rec, true
			out.LoadState = string(rec.State)
			out.LoadReason = rec.Reason
		}
	}
	applyUnavailable := func(b ViewBinding) ViewBinding {
		if hasPendingLoad && pendingLoad.State.Unavailable() {
			b.Composed = false
			b.Reason = fmt.Sprintf("repository load %s: %s", pendingLoad.State, pendingLoad.Reason)
			b.Chain = append(b.Chain, fmt.Sprintf("configured repository %s load state is %s: %s", pendingLoad.Root, pendingLoad.State, pendingLoad.Reason))
		}
		return b
	}

	checkout, found, err := l.checkoutForPath(ctx, abs)
	if err != nil {
		return applyUnavailable(out), err
	}
	if !found {
		if hasPendingLoad {
			out.Reason = fmt.Sprintf("repository load %s: %s", pendingLoad.State, pendingLoad.Reason)
			out.Chain = append(out.Chain, fmt.Sprintf("configured repository %s load state is %s: %s", pendingLoad.Root, pendingLoad.State, pendingLoad.Reason))
			return out, nil
		}
		out.Reason = "no registered checkout contains this path"
		out.Chain = append(out.Chain, "path "+abs+" is inside no registered checkout")
		if prefix := l.ResolvePrefix(abs); prefix != "" {
			out.RepoPrefix = prefix
			out.GraphID = GraphIDFor(prefix)
			out.Chain = append(out.Chain, "corpus "+prefix+" serves it as an ordinary tracked repository")
		}
		return out, nil
	}

	out.Matched = true
	out.FamilyID = checkout.FamilyID
	out.CheckoutID = checkout.CheckoutID
	out.AdminName = checkout.AdminName
	out.RootPath = checkout.RootPath
	out.CheckoutState = string(checkout.State)
	out.DesiredMode = string(checkout.DesiredMode)
	out.EffectiveMode = string(checkout.EffectiveMode)
	out.CoordinatorLive = l.hasCoordinator(checkout.CheckoutID)
	out.Chain = append(out.Chain,
		"checkout "+checkout.AdminName+" ("+checkout.CheckoutID+") owns the longest root containing the path")

	graphs, err := l.catalog.ListDedicatedGraphs(ctx, checkout.FamilyID)
	if err != nil {
		return out, err
	}
	var owned, primary *store_sqlite.DedicatedGraph
	for i := range graphs {
		if graphs[i].OwnerCheckoutID == checkout.CheckoutID {
			owned = &graphs[i]
		}
		if graphs[i].IsPrimaryBase {
			primary = &graphs[i]
		}
	}
	if primary != nil {
		out.PrimaryGraphID = primary.GraphID
	}

	refusal := VerifyCheckoutFolder(l.cfgMgr, checkout)
	if refusal != nil {
		checkout.State = store_sqlite.CheckoutStateUnavailable
		out.CheckoutState = string(checkout.State)
	}
	if checkout.State != store_sqlite.CheckoutStateReady {
		// Grace is read-only and never exact. Prefer the family's primary even
		// when this checkout used to be dedicated; if the missing checkout owns
		// that primary, the same corpus remains a fallback rather than being
		// presented as a live working-copy view.
		fallback := primary
		if fallback == nil {
			fallback = owned
		}
		if fallback != nil {
			out.GraphID, out.RepoPrefix = fallback.GraphID, fallback.RepoPrefix
		}
		out.Reason = "the checkout is " + string(checkout.State) + ", so its graph is available only as a read-only fallback"
		out.Chain = append(out.Chain, "state is "+string(checkout.State)+": no checkout-specific layers are composed")
		if refusal != nil {
			out.Reason += ": " + refusal.Error()
			out.Chain = append(out.Chain, refusal.Error())
		}
		return applyUnavailable(out), nil
	}

	if checkout.EffectiveMode != store_sqlite.CheckoutModeAutomatic {
		out.Reason = "the checkout is dedicated, so its own corpus answers directly"
		out.Chain = append(out.Chain, "mode is "+string(checkout.EffectiveMode)+": no layers are composed")
		if owned != nil {
			out.GraphID, out.RepoPrefix = owned.GraphID, owned.RepoPrefix
			out.Chain = append(out.Chain, "corpus "+owned.RepoPrefix+" holds its nodes")
		}
		return applyUnavailable(out), nil
	}
	out.Chain = append(out.Chain, "mode is automatic: the family's primary corpus is the base")

	if primary == nil {
		out.Reason = "the family has no primary corpus to compose over"
		return applyUnavailable(out), nil
	}
	out.GraphID, out.RepoPrefix = primary.GraphID, primary.RepoPrefix

	route, routed, err := l.catalog.GetCheckoutRoute(ctx, checkout.CheckoutID)
	if err != nil {
		return applyUnavailable(out), err
	}
	if !routed {
		out.Reason = "the checkout has no route, so the base corpus answers"
		return applyUnavailable(out), nil
	}
	out.Route = routeOverviewOf(route)
	out.GraphID = route.GraphID
	out.Chain = append(out.Chain, fmt.Sprintf(
		"route points at graph %s with commit generation %d and dirty generation %d",
		route.GraphID, route.CommitGenerationID, route.DirtyGenerationID))
	if !graphview.RouteReady(route) {
		out.Reason = "the route is " + string(route.State) + " and does not name both generations yet"
		return applyUnavailable(out), nil
	}
	if hasPendingLoad && pendingLoad.State.Unavailable() {
		return applyUnavailable(out), nil
	}
	out.Composed = true
	dirty, found, err := l.catalog.GetViewGeneration(ctx, route.DirtyGenerationID)
	if err != nil {
		return out, err
	}
	if found && l.CheckoutRouteBehind(checkout.CheckoutID, checkout.RootPath, dirty.LowerViewFingerprint) {
		out.Route.State = string(store_sqlite.RoutePending)
		out.Route.Ready = false
		out.Reason = "the last published composed view is behind the checkout"
		out.Chain = append(out.Chain, out.Reason)
		return out, nil
	}
	out.Chain = append(out.Chain, "both layers are published: the composed checkout view answers")
	return out, nil
}

// CheckoutRouteBehind compares a linked route's fingerprint with the live
// coordinator's working-tree evidence. A dormant coordinator or an unknown
// fingerprint supplies no evidence. The coordinator lock is released before
// consulting the sampler and checking the recorded HEAD files.
func (l *CheckoutLifecycle) CheckoutRouteBehind(checkoutID, root, fingerprint string) bool {
	if l == nil || fingerprint == "" {
		return false
	}
	l.coordMu.Lock()
	c := l.coordinators[checkoutID]
	l.coordMu.Unlock()
	return c != nil && pathkey.EqualPaths(c.root, root) && c.sampler.ObservedRouteBehind(fingerprint)
}

// checkoutForPath finds the registered checkout a path sits in, preferring the
// longest matching root so a worktree nested inside another checkout resolves
// to itself.
func (l *CheckoutLifecycle) checkoutForPath(
	ctx context.Context, path string,
) (store_sqlite.Checkout, bool, error) {
	families, err := l.catalog.ListRepositoryFamilies(ctx)
	if err != nil {
		return store_sqlite.Checkout{}, false, err
	}
	spellings := pathSpellings(path)
	// Resolve the request once, lazily: a catalog of unrelated roots must
	// not repeat symlink resolution for the same input on every comparison.
	canonicalPath := sync.OnceValue(func() string { return pathkey.CanonicalPath(path) })
	var (
		best  store_sqlite.Checkout
		found bool
	)
	for _, family := range families {
		checkouts, err := l.catalog.ListCheckouts(ctx, family.FamilyID)
		if err != nil {
			return store_sqlite.Checkout{}, false, err
		}
		for _, checkout := range checkouts {
			if checkout.RootPath == "" {
				continue
			}
			root := filepath.Clean(checkout.RootPath)
			if !containsAnySpelling(spellings, root, canonicalPath) {
				continue
			}
			if !found || len(root) > len(filepath.Clean(best.RootPath)) {
				best, found = checkout, true
			}
		}
	}
	return best, found, nil
}

// pathSpellings is the ways one path may be written: as the caller gave it,
// and with its symlinks resolved.
//
// Git spells every worktree root with its symlinks resolved, and a caller
// spells its working directory the way the shell handed it over — which on
// macOS is a path through /var into /private/var. Comparing one spelling only
// would report "no registered checkout contains this path" for a directory
// that plainly is one.
func pathSpellings(path string) []string {
	cleaned := filepath.Clean(path)
	if abs, err := filepath.Abs(path); err == nil {
		cleaned = abs
	}
	out := []string{cleaned}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		if resolved = filepath.Clean(resolved); resolved != cleaned {
			out = append(out, resolved)
		}
	}
	return out
}

// containsAnySpelling reports whether root contains any spelling of a path.
func containsAnySpelling(spellings []string, root string, canonicalPath func() string) bool {
	for _, spelling := range spellings {
		if pathkey.HasPathPrefix(spelling, root) {
			return true
		}
	}
	return pathkey.HasPathPrefix(canonicalPath(), pathkey.CanonicalPath(root))
}

// --- forced reconciliation ----------------------------------------------

// ReconcileFamily runs one family's reconciliation now and applies the
// coordinator dispositions it reports.
//
// It is the administrative force-reconcile: the janitor asks the same question
// on its own schedule, and this is how an operator who has just moved a
// worktree gets the answer without waiting an hour for it. Unlike the read
// model it does probe the filesystem — that is the whole point of asking.
func (l *CheckoutLifecycle) ReconcileFamily(ctx context.Context, familyID string) (reconcile.FamilyReport, error) {
	return l.reconcileFamily(ctx, familyID, true)
}

// ReconcileFamilyDeferredRetirement reconciles and publishes one family's
// topology while leaving coordinator retirement backlogs for the dedicated
// bounded-slice worker. It is for asynchronous topology nudges; administrative
// force-reconcile callers retain ReconcileFamily's synchronous cleanup contract.
func (l *CheckoutLifecycle) ReconcileFamilyDeferredRetirement(
	ctx context.Context, familyID string,
) (reconcile.FamilyReport, error) {
	return l.reconcileFamily(ctx, familyID, false)
}

func (l *CheckoutLifecycle) reconcileFamily(
	ctx context.Context, familyID string, sweepRetirements bool,
) (reconcile.FamilyReport, error) {
	if l == nil || l.rec == nil {
		return reconcile.FamilyReport{}, errNoCatalog
	}
	if familyID == "" {
		return reconcile.FamilyReport{}, fmt.Errorf("%w: no family given", ErrCheckoutNotTracked)
	}
	defer l.beginBatch()()
	baseline := l.repoSetFingerprint()
	report, err := l.reconcileCatalogFamily(ctx, familyID, "")
	if err != nil {
		return reconcile.FamilyReport{}, err
	}
	l.applyCoordinators(ctx, report)
	l.scheduleFamilyRetry(report)
	if sweepRetirements {
		l.sweepRetirements(ctx)
	}
	if familyReportRemoved(report) {
		l.saveConfig("reconcile")
		l.notifyFamilyChanged(baseline)
	}
	return report, nil
}

// ResolveFamilyID exposes the selector resolution the administrative surfaces
// share: a family id, a graph id, a repo prefix or a path all name one family.
func (l *CheckoutLifecycle) ResolveFamilyID(ctx context.Context, selector string) (string, error) {
	if l == nil || l.catalog == nil {
		return "", errNoCatalog
	}
	return l.resolveFamilyID(ctx, selector)
}
