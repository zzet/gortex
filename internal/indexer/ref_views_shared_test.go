package indexer

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/reconcile"
)

type refViewFixture struct {
	t *testing.T

	store   *store_sqlite.Store
	catalog *store_sqlite.Catalog

	// repo is the repository the corpus was indexed from. Its working tree
	// stays on main for the whole of every test: a ref view exists precisely
	// to serve state nobody has checked out.
	repo string

	familyID   string
	graphID    string
	checkoutID string
	// treeA is the committed tree main holds, and the tree the corpus holds.
	treeA string
}

// publishCommittedBase gives graphBase a committed, immutable owner generation.
func publishCommittedBase(t *testing.T, f *refViewFixture) int64 {
	t.Helper()
	ctx := t.Context()
	id, err := f.catalog.CreateViewGeneration(ctx, store_sqlite.ViewGeneration{
		OwnerKind:         checkoutLayerOwnerKind,
		GraphID:           f.graphID,
		CheckoutID:        f.checkoutID,
		GenerationKind:    "dedicated",
		TreeOID:           f.treeA,
		ConfigHash:        "demand-config",
		ExtractorVersions: "demand-extractors",
		ResolverVersion:   "demand-resolver",
		State:             store_sqlite.ViewGenerationBuilding,
		CreatedAt:         time.Now().Unix(),
	})
	require.NoError(t, err)
	require.Positive(t, id)
	require.NoError(t, f.catalog.PublishViewGeneration(ctx, id, time.Now().Unix()))

	graph, found, err := f.catalog.GetDedicatedGraph(ctx, f.graphID)
	require.NoError(t, err)
	require.True(t, found)
	graph.ActiveGenerationID = id
	require.NoError(t, f.catalog.UpsertDedicatedGraph(ctx, graph))
	return id
}

func (f *refViewFixture) certifiedManager(barrier func(), tune func(*RefViewManagerConfig)) *RefViewManager {
	f.t.Helper()
	return f.managerTuned(f.t, barrier, func(cfg *RefViewManagerConfig) {
		cfg.ConfigSections = dedicatedBaseConfigSections(config.Default())
		cfg.Leases = graphview.NewLeaseManager()
		require.NoError(f.t, cfg.Leases.RegisterRepositoryOwner(graphview.RepositoryOwner{
			GraphID: f.graphID, CheckoutID: f.checkoutID, RepoPrefix: builderRepoPrefix, Incarnation: "incarnation-refview",
		}))
		if tune != nil {
			tune(cfg)
		}
	})
}

func (f *refViewFixture) commitRequest(commit string) RefViewRequest {
	req := f.request(commit)
	req.SelectorKind = gitstate.ViewSelectorCommit
	return req
}

func (f *refViewFixture) selectReady(m *RefViewManager, req RefViewRequest) RefViewResult {
	f.t.Helper()
	result, err := m.EnsureRefView(f.t.Context(), req)
	require.NoError(f.t, err)
	require.Equal(f.t, store_sqlite.RefViewReady, result.State)
	require.Positive(f.t, result.GenerationID)
	return result
}

func newRefViewFixture(t *testing.T) *refViewFixture {
	t.Helper()
	builderIsolateGit(t)

	repo := builderTempDir(t, "refview")
	builderGit(t, repo, "init", "--initial-branch=main")
	builderWriteTree(t, repo, builderTreeA())
	builderGit(t, repo, "add", "-A")
	builderGit(t, repo, "commit", "-m", "A")
	treeA := builderGit(t, repo, "rev-parse", "HEAD^{tree}")

	store := builderOpenStore(t, "refview")
	builderIndex(t, store, repo)

	f := &refViewFixture{
		t:          t,
		store:      store,
		catalog:    store.Catalog(),
		repo:       repo,
		familyID:   "family-refview",
		graphID:    GraphIDFor(builderRepoPrefix),
		checkoutID: "checkout-refview",
		treeA:      treeA,
	}
	f.writeCatalogIdentity()
	return f
}

// writeCatalogIdentity records what the reconciler would have recorded: the
// family, the checkout the corpus came from, and its dedicated graph.
func (f *refViewFixture) writeCatalogIdentity() {
	f.t.Helper()
	ctx := context.Background()
	now := time.Now().Unix()

	err := f.catalog.UpsertRepositoryFamily(ctx, store_sqlite.RepositoryFamily{
		FamilyID:          f.familyID,
		CommonDirIdentity: filepath.Join(f.repo, ".git"),
		State:             reconcile.FamilyStateReady,
		CreatedAt:         now,
		LastSeen:          now,
	})
	if err != nil {
		f.t.Fatalf("upsert family: %v", err)
	}

	err = f.catalog.AllocateCheckout(ctx, store_sqlite.Checkout{
		CheckoutID:     f.checkoutID,
		Incarnation:    "incarnation-refview",
		FamilyID:       f.familyID,
		RootPath:       f.repo,
		GitDir:         filepath.Join(f.repo, ".git"),
		AdminName:      "@main",
		State:          store_sqlite.CheckoutStateReady,
		DesiredMode:    store_sqlite.CheckoutModeDedicated,
		EffectiveMode:  store_sqlite.CheckoutModeDedicated,
		HeadRef:        "refs/heads/main",
		HeadTree:       f.treeA,
		LastAccessible: now,
		LastSeen:       now,
	})
	if err != nil {
		f.t.Fatalf("allocate the checkout: %v", err)
	}

	err = f.catalog.UpsertDedicatedGraph(ctx, store_sqlite.DedicatedGraph{
		GraphID:         f.graphID,
		OwnerCheckoutID: f.checkoutID,
		RepoPrefix:      builderRepoPrefix,
		FamilyID:        f.familyID,
		IsPrimaryBase:   true,
		State:           reconcile.GraphStateReady,
	})
	if err != nil {
		f.t.Fatalf("bind the dedicated graph: %v", err)
	}
}

// commitTree commits a tree on a scratch branch and leaves the working tree
// back on main, so the only trace of the commit is in the object store. Its
// commit and tree ids are what a ref is then pointed at.
func (f *refViewFixture) commitTree(tree map[string]string, message string) (commit, treeOID string) {
	f.t.Helper()
	builderGit(f.t, f.repo, "switch", "--force-create", "scratch", "main")
	builderWriteTree(f.t, f.repo, tree)
	builderGit(f.t, f.repo, "add", "-A")
	builderGit(f.t, f.repo, "commit", "-m", message)
	commit = builderGit(f.t, f.repo, "rev-parse", "HEAD^{commit}")
	treeOID = builderGit(f.t, f.repo, "rev-parse", "HEAD^{tree}")
	builderGit(f.t, f.repo, "switch", "--force", "main")
	return commit, treeOID
}

// recommit builds a new commit carrying the SAME tree as its parent — an
// amend, a rebase, an empty commit. It writes a commit object directly, so
// nothing is checked out and no ref moves.
func (f *refViewFixture) recommit(parent string) string {
	f.t.Helper()
	tree := builderGit(f.t, f.repo, "rev-parse", parent+"^{tree}")
	return builderGit(f.t, f.repo, "commit-tree", tree, "-p", parent, "-m", "same tree, new commit")
}

func (f *refViewFixture) setRef(ref, oid string) {
	f.t.Helper()
	builderGit(f.t, f.repo, "update-ref", ref, oid)
}

func (f *refViewFixture) manager(t *testing.T, barrier func()) *RefViewManager {
	t.Helper()
	return f.managerTuned(t, barrier, nil)
}

// managerTuned builds a manager whose build timings the caller may narrow.
// The production windows are minutes wide, which is exactly what a test that
// drives them cannot wait for.
func (f *refViewFixture) managerTuned(t *testing.T, barrier func(), tune func(*RefViewManagerConfig)) *RefViewManager {
	t.Helper()
	cfg := RefViewManagerConfig{
		Store:        f.store,
		Builder:      builderNewBuilder(f.store),
		Config:       config.Default().Index,
		Logger:       zap.NewNop(),
		buildBarrier: barrier,
	}
	if tune != nil {
		tune(&cfg)
	}
	manager, err := NewRefViewManager(cfg)
	if err != nil {
		t.Fatalf("NewRefViewManager: %v", err)
	}
	return manager
}

// viewID is the catalog id a request for one ref lands on.
func (f *refViewFixture) viewID(ref string) string {
	req := f.request(ref)
	req.EnrichmentProfile = defaultEnrichmentProfile
	return refViewID(req)
}

// awaitBuildState waits for a view's single attempt to reach one state. A
// build detached from its request finishes on its own goroutine, so the only
// thing a test can wait on is the row it closes.
func (f *refViewFixture) awaitBuildState(refViewID string, want store_sqlite.ViewGenerationState) {
	f.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		rows := f.builds(refViewID)
		if len(rows) == 1 && rows[0].State == want {
			return
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("build rows = %+v, want one attempt in state %q", rows, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// awaitBuildProgress waits for a view's single attempt to report progress at
// or past one stamp.
func (f *refViewFixture) awaitBuildProgress(refViewID string, want int64) {
	f.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		rows := f.builds(refViewID)
		if len(rows) == 1 && rows[0].LastProgress >= want {
			return
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("build rows = %+v, want one attempt reporting progress at or past %d", rows, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (f *refViewFixture) request(ref string) RefViewRequest {
	return RefViewRequest{
		GraphID:       f.graphID,
		SelectorKind:  gitstate.ViewSelectorGitRef,
		SelectorValue: ref,
		RepoDir:       f.repo,
		RepoPrefix:    builderRepoPrefix,
		WorkspaceID:   builderRepoPrefix,
		ProjectID:     builderRepoPrefix,
	}
}

func (f *refViewFixture) view(refViewID string) store_sqlite.RefView {
	f.t.Helper()
	view, found, err := f.catalog.GetRefView(context.Background(), refViewID)
	if err != nil || !found {
		f.t.Fatalf("read ref view %s: found=%v err=%v", refViewID, found, err)
	}
	return view
}

func (f *refViewFixture) builds(refViewID string) []store_sqlite.RefViewBuild {
	f.t.Helper()
	rows, err := f.catalog.ListRefViewBuilds(context.Background(), refViewID)
	if err != nil {
		f.t.Fatalf("list ref view builds: %v", err)
	}
	return rows
}

// generations enumerates every generation a ref view build produced, in any
// state.
func (f *refViewFixture) generations() []store_sqlite.ViewGeneration {
	f.t.Helper()
	rows, err := f.catalog.ListViewGenerations(context.Background(),
		store_sqlite.ViewGenerationFilter{OwnerKind: refViewOwnerKind})
	if err != nil {
		f.t.Fatalf("list view generations: %v", err)
	}
	return rows
}

func (f *refViewFixture) generation(id int64) store_sqlite.ViewGeneration {
	f.t.Helper()
	row, found, err := f.catalog.GetViewGeneration(context.Background(), id)
	if err != nil || !found {
		f.t.Fatalf("read generation %d: found=%v err=%v", id, found, err)
	}
	return row
}
