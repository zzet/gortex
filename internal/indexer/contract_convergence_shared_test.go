package indexer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/reconcile"
	"github.com/zzet/gortex/internal/search"
	"go.uber.org/zap"
)

// contractJobFixture is one real primary repository with the installed
// journal, a certified baseline and the production capture: a job's reads are
// proven against real receipt stamps, and saves go through the real door.
type contractJobFixture struct {
	t         *testing.T
	store     *store_sqlite.Store
	root      string
	mi        *MultiIndexer
	options   ContractFollowupCaptureOptions
	epoch     atomic.Uint64
	mu        sync.Mutex
	published chan struct{}
	layers    int
	// adjust, when set, edits each job's captured snapshot.
	adjust func(*ContractFollowupSnapshot)
	// onWait, when set, runs as a job starts waiting for a Published event.
	onWait func()
	// logger, when set, receives each job's lines.
	logger *zap.Logger
}

func newContractJobFixture(t *testing.T, files map[string]string) *contractJobFixture {
	t.Helper()
	return newContractJobFixtureWithRegistry(t, files, newTestRegistry())
}

func newContractJobFixtureWithRegistry(t *testing.T, files map[string]string, registry *parser.Registry) *contractJobFixture {
	t.Helper()
	ctx := t.Context()
	_, store := newSQLiteIndexer(t)
	f := &contractJobFixture{t: t, store: store, root: t.TempDir(), published: make(chan struct{})}
	for name, text := range files {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(f.root, name)), 0o755))
		writeFile(t, filepath.Join(f.root, name), text)
	}
	cfg := &config.GlobalConfig{Repos: []config.RepoEntry{{Name: "fixture", Path: f.root}}}
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	cfg.SetConfigPath(configPath)
	require.NoError(t, cfg.Save())
	manager, err := config.NewConfigManager(configPath)
	require.NoError(t, err)
	f.mi = NewMultiIndexer(store, registry, search.NewNull(), manager, zap.NewNop())
	t.Cleanup(func() { _ = f.mi.Close(context.Background()) })
	f.mi.SetContractCoreRuntime(ContractCoreRuntimeHooks{Published: func(context.Context, string, string) { f.announce() }})
	results, err := f.mi.IndexAll()
	require.NoError(t, err)
	require.Empty(t, results["fixture"].FailedFiles)
	f.options = ContractFollowupCaptureOptions{Context: ctx, Store: store, Materializer: &graphview.Materializer{Store: store, Catalog: store.Catalog(), Leases: graphview.NewLeaseManager()}, MultiIndexer: f.mi, Registry: f.mi.registry, Config: config.Default().Index, Logger: zap.NewNop(), Yield: func(ctx context.Context) error { return ctx.Err() }}
	require.NoError(t, reconcilePrimaryContractBaseline(ctx, f.options, "fixture"))
	return f
}

func (f *contractJobFixture) announce() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.epoch.Add(1)
	close(f.published)
	f.published = make(chan struct{})
}

func (f *contractJobFixture) waitPublished(ctx context.Context, since uint64, until time.Time) bool {
	if f.onWait != nil {
		f.onWait()
	}
	timer := time.NewTimer(time.Until(until))
	defer timer.Stop()
	for {
		f.mu.Lock()
		changed := f.published
		f.mu.Unlock()
		if f.epoch.Load() > since {
			return true
		}
		select {
		case <-changed:
		case <-timer.C:
			return false
		case <-ctx.Done():
			return false
		}
	}
}

// save writes a file and runs the real incremental door: journal begin, core
// write, accept, Published.
func (f *contractJobFixture) save(name, text string) {
	f.t.Helper()
	path := filepath.Join(f.root, name)
	require.NoError(f.t, os.MkdirAll(filepath.Dir(path), 0o755))
	writeFile(f.t, path, text)
	future := time.Now().Add(time.Duration(f.epoch.Load()+1) * time.Minute)
	require.NoError(f.t, os.Chtimes(path, future, future))
	_, err := f.mi.IncrementalReindexRepo("fixture", []string{path})
	require.NoError(f.t, err)
}

// saveKeepingKey saves a file through the real door and then restores the
// namespace's input-state row to what it was: the receipt, the core rows and
// the write seq move, the attachment key does not. It is the shape of an
// edit whose receipt carries no key move to the readers it affects (the
// unmoved-key class), placed exactly where a test needs it.
func (f *contractJobFixture) saveKeepingKey(name, text string) {
	f.t.Helper()
	ctx := context.Background()
	before, found, err := f.store.ContractInputStateContext(ctx, "fixture", "")
	require.NoError(f.t, err)
	require.True(f.t, found)
	f.save(name, text)
	f.restoreKey(before)
}

func (f *contractJobFixture) restoreKey(before graph.ContractInputState) {
	f.t.Helper()
	ctx := context.Background()
	after, _, err := f.store.ContractInputStateContext(ctx, "fixture", "")
	require.NoError(f.t, err)
	if after == before {
		return
	}
	restored := before
	restored.Accepted = false
	require.NoError(f.t, f.store.BeginContractInputMutationContext(ctx, &after, restored, nil))
	require.NoError(f.t, f.store.AcceptContractInputMutationContext(ctx, restored))
}

// saveHeld saves a file through the real door with its accept held: the
// mutation completes every core write and ends the way an overtaken one
// does, settled, never accepted, with no Published event.
func (f *contractJobFixture) saveHeld(name, text string) {
	f.t.Helper()
	hold := func(repo string) bool { return repo == "fixture" }
	contractCoreAcceptHold.Store(&hold)
	defer contractCoreAcceptHold.Store(nil)
	f.save(name, text)
}

// saveInFlight is saveHeld followed by a rewrite of the file's receipt,
// unaccepted with the same identity, whose body then ends its core writes:
// the core rows are the save's, complete, the core-write window is closed,
// and the receipt stays in flight, neither accepted nor settled, until the
// next write of the path, the state of a save overtaken before it settles.
func (f *contractJobFixture) saveInFlight(name, text string) {
	f.t.Helper()
	f.saveHeld(name, text)
	path := "fixture/" + name
	f.stageInFlight(path)
	f.store.EndContractCoreWrites("fixture", "", f.store.ContractReceiptWriteSeqs("fixture", "", []string{path}))
}

// stageInFlight rewrites path's receipt unaccepted with the same identity and
// leaves its core rows as they are: an apply that staged its receipt and has
// not ended its core writes, its core-write window open.
func (f *contractJobFixture) stageInFlight(path string) {
	f.t.Helper()
	ctx := context.Background()
	row, _, err := f.store.ContractBoundaryReceiptContext(ctx, "fixture", "", path)
	require.NoError(f.t, err)
	require.NotNil(f.t, row)
	staged := *row
	staged.Accepted = false
	staged.Previous = nil
	require.NoError(f.t, f.store.SetContractBoundaryReceiptsContext(ctx, []graph.ContractBoundaryReceipt{staged}))
}

// saveHeldKeepingKey is saveHeld with the namespace's input-state row
// restored, as saveKeepingKey does.
func (f *contractJobFixture) saveHeldKeepingKey(name, text string) {
	f.t.Helper()
	before, found, err := f.store.ContractInputStateContext(context.Background(), "fixture", "")
	require.NoError(f.t, err)
	require.True(f.t, found)
	f.saveHeld(name, text)
	f.restoreKey(before)
}

func (f *contractJobFixture) removeKeepingKey(name string) {
	f.t.Helper()
	before, found, err := f.store.ContractInputStateContext(context.Background(), "fixture", "")
	require.NoError(f.t, err)
	require.True(f.t, found)
	f.remove(name)
	f.restoreKey(before)
}

func (f *contractJobFixture) remove(name string) {
	f.t.Helper()
	path := filepath.Join(f.root, name)
	require.NoError(f.t, os.Remove(path))
	_, err := f.mi.IncrementalReindexRepo("fixture", []string{path})
	require.NoError(f.t, err)
}

// beginHeld rewrites path's receipt unaccepted with the same identity and
// removes its core rows: the state between an apply's begin and its add.
// The returned func re-adds the rows and accepts the receipt.
func (f *contractJobFixture) beginHeld(path string) func() {
	f.t.Helper()
	ctx := context.Background()
	staged, nodes, edges, err := f.evictStaged(path)
	require.NoError(f.t, err)
	return func() {
		f.t.Helper()
		require.NoError(f.t, f.store.AddBatchChecked(nodes, edges))
		require.NoError(f.t, f.store.AcceptContractBoundaryReceiptsContext(ctx, []graph.ContractBoundaryReceipt{staged}))
		f.announce()
	}
}

// evictStaged rewrites path's receipt unaccepted with the same identity,
// opening its core-write window, and removes its core rows, returning the
// staged row and the rows to re-add. It is safe off the test goroutine.
func (f *contractJobFixture) evictStaged(path string) (graph.ContractBoundaryReceipt, []*graph.Node, []*graph.Edge, error) {
	ctx := context.Background()
	row, _, err := f.store.ContractBoundaryReceiptContext(ctx, "fixture", "", path)
	if err != nil {
		return graph.ContractBoundaryReceipt{}, nil, nil, err
	}
	if row == nil {
		return graph.ContractBoundaryReceipt{}, nil, nil, fmt.Errorf("no receipt for %s", path)
	}
	staged := *row
	staged.Accepted = false
	staged.Previous = nil
	if err := f.store.SetContractBoundaryReceiptsContext(ctx, []graph.ContractBoundaryReceipt{staged}); err != nil {
		return graph.ContractBoundaryReceipt{}, nil, nil, err
	}
	nodes := f.store.GetFileNodes(path)
	ids := make([]string, 0, len(nodes))
	for _, node := range nodes {
		ids = append(ids, node.ID)
	}
	var edges []*graph.Edge
	for _, list := range f.store.GetOutEdgesByNodeIDs(ids) {
		edges = append(edges, list...)
	}
	// Eviction also tears other files' edges into these nodes; the add
	// re-states them, as the incremental apply does.
	type edgeKey struct {
		from, to, file string
		kind           graph.EdgeKind
		line           int
	}
	seen := make(map[edgeKey]bool, len(edges))
	for _, edge := range edges {
		seen[edgeKey{edge.From, edge.To, edge.FilePath, edge.Kind, edge.Line}] = true
	}
	for _, list := range f.store.GetInEdgesByNodeIDs(ids) {
		for _, edge := range list {
			if key := (edgeKey{edge.From, edge.To, edge.FilePath, edge.Kind, edge.Line}); !seen[key] {
				seen[key] = true
				edges = append(edges, edge)
			}
		}
	}
	f.store.EvictFiles([]string{path})
	return staged, nodes, edges, nil
}

// job captures the current inputs and runs one attachment job.
func (f *contractJobFixture) job(hooks *contractConvergenceHooks, yield func(context.Context) error) (ContractFollowupReport, error) {
	f.t.Helper()
	f.layers++
	return runFixtureContractJob(f.t, f.options, contractFixtureJob{hooks: hooks, yield: yield, layer: f.layers, adjust: f.adjust,
		epoch: f.epoch.Load, wait: f.waitPublished, logger: f.logger})
}

// contractFixtureJob is one job's knobs: test hooks, the yield, the payload
// layer's creation order, a snapshot adjustment, the Published source and the
// job's logger.
type contractFixtureJob struct {
	capture           ContractFollowupCapture
	otherActorWaiting func() bool
	scratchParent     string
	cache             **contractDeltaCache
	hooks             *contractConvergenceHooks
	yield             func(context.Context) error
	layer             int
	adjust            func(*ContractFollowupSnapshot)
	epoch             func() uint64
	wait              func(context.Context, uint64, time.Time) bool
	logger            *zap.Logger
}

// runFixtureContractJob captures the primary fixture repository's current
// inputs through the production capture and runs one attachment job.
func runFixtureContractJob(t *testing.T, options ContractFollowupCaptureOptions, job contractFixtureJob) (ContractFollowupReport, error) {
	t.Helper()
	ctx := t.Context()
	inputs, err := options.Materializer.CaptureContractInputs(ctx, nil, "fixture", "")
	require.NoError(t, err)
	require.True(t, inputs.State.Accepted)
	capture := job.capture
	if capture == nil {
		capture = NewContractFollowupCapture(options)
	}
	snapshot, targets, err := capture(ctx, nil, inputs, "fixture", "")
	require.NoError(t, err)
	require.Len(t, targets, 1)
	snapshot.Work = targets[0].Work
	if job.adjust != nil {
		job.adjust(&snapshot)
	}
	_, payload, err := options.Store.BeginPayloadGeneration(ctx, store_sqlite.PayloadGenerationRequest{OwnerKind: "dedicated_graph", GraphID: "contract-job", LayerID: "job-" + time.Now().Format(time.RFC3339Nano), GenerationKind: "contract_analysis", ConfigHash: "job-config", ExtractorVersions: `{"go":"1"}`, ResolverVersion: "contract-only", CreatedAt: int64(job.layer)})
	require.NoError(t, err)
	yield := job.yield
	if yield == nil {
		yield = options.Yield
	}
	logger := job.logger
	if logger == nil {
		logger = zap.NewNop()
	}
	req := ContractFollowupRequest{RebuildReason: ContractFollowupUnknownInterval, Snapshot: snapshot, Payload: payload, Catalog: targets[0].Catalog, Registry: options.Registry, Config: options.Config, RepoConfigs: snapshot.RepoConfigs, Leases: options.Materializer.Leases, Logger: logger, Yield: yield,
		PublishedEpoch: job.epoch, WaitPublished: job.wait, OtherActorWaiting: job.otherActorWaiting, ScratchParent: job.scratchParent, convergenceHooks: job.hooks}
	if job.cache != nil {
		session, sessionErr := newContractDeltaSession(*job.cache, snapshot, options.Config)
		require.NoError(t, sessionErr)
		req.delta = session
		defer func() { *job.cache = session.cache }()
	}
	return RunContractFollowup(ctx, req)
}

// contracts reads the published attachment of the current inputs.
func (f *contractJobFixture) contracts() map[string]*graph.Node {
	f.t.Helper()
	return publishedFixtureContracts(f.t, f.options)
}

func publishedFixtureContracts(t *testing.T, options ContractFollowupCaptureOptions) map[string]*graph.Node {
	t.Helper()
	ctx := t.Context()
	inputs, err := options.Materializer.CaptureContractInputs(ctx, nil, "fixture", "")
	require.NoError(t, err)
	analysis, err := options.Materializer.OpenContractAnalysisForInputs(ctx, nil, inputs)
	require.NoError(t, err)
	defer analysis.Close()
	nodes, err := analysis.NodesByKindsContext(ctx, []graph.NodeKind{graph.KindContract})
	require.NoError(t, err)
	out := make(map[string]*graph.Node, len(nodes))
	for _, node := range nodes {
		out[node.ID] = node
	}
	return out
}

func contractIDs(nodes map[string]*graph.Node) []string {
	ids := make([]string, 0, len(nodes))
	for id := range nodes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

const (
	jobRoutes = "package fixture\nfunc register(r Router) { r.GET(RoutePath, users) }\nfunc users() {}\n"
	jobConsts = "package fixture\nconst RoutePath = \"/before\"\n"
	jobHelper = "package fixture\nfunc Helper() int { return 1 }\n"
)

func newRouteConstantFixture(t *testing.T) *contractJobFixture {
	return newContractJobFixture(t, map[string]string{"routes.go": jobRoutes, "consts.go": jobConsts, "helper.go": jobHelper})
}

// coldContracts builds the published contract set an independent job over
// the given final file state produces: the equivalence target.
func coldContracts(t *testing.T, files map[string]string) map[string]*graph.Node {
	t.Helper()
	cold := newContractJobFixture(t, files)
	report, err := cold.job(nil, nil)
	require.NoError(t, err)
	require.True(t, report.Published)
	return cold.contracts()
}

// contractColdOracles memoizes coldContracts by file set across one test's
// rows: a cold build depends on nothing but its files, so rows that end on
// the same files compare against one build. Callers only read the result.
type contractColdOracles map[string]map[string]*graph.Node

func (o contractColdOracles) contracts(t *testing.T, files map[string]string) map[string]*graph.Node {
	t.Helper()
	key := fmt.Sprint(files) // map keys print sorted
	if nodes, ok := o[key]; ok {
		return nodes
	}
	nodes := coldContracts(t, files)
	o[key] = nodes
	return nodes
}

func contractMeta(nodes map[string]*graph.Node) map[string]any {
	out := make(map[string]any, len(nodes))
	for id, node := range nodes {
		out[id] = node.Meta
	}
	return out
}

// contractFailingGoExtractor is the Go extractor except that source holding
// EXTRACT_FAIL fails extraction, the content failure an unparseable save is.
type contractFailingGoExtractor struct{ *languages.GoExtractor }

func (e contractFailingGoExtractor) Extract(path string, src []byte) (*parser.ExtractionResult, error) {
	return e.ExtractWithOptions(path, src, parser.ExtractionOptions{})
}

func (e contractFailingGoExtractor) ExtractWithOptions(path string, src []byte, opts parser.ExtractionOptions) (*parser.ExtractionResult, error) {
	if bytes.Contains(src, []byte("EXTRACT_FAIL")) {
		return nil, errors.New("go: unparseable source")
	}
	return e.GoExtractor.ExtractWithOptions(path, src, opts)
}

// newFixtureScanner builds a stamp scanner over the fixture's primary chain.
func newFixtureScanner(t *testing.T, f *contractJobFixture) *contractStampScanner {
	t.Helper()
	inputs, err := f.options.Materializer.CaptureContractInputs(t.Context(), nil, "fixture", "")
	require.NoError(t, err)
	return newContractStampScanner(inputs, map[string][]*store_sqlite.Store{"fixture": {f.store.AtGeneration(0)}}, nil)
}

// rewriteReceipt stages path's receipt with a new identity: one gen-0
// receipt write through a handle other than the scanner's.
func (f *contractJobFixture) rewriteReceipt(path, marker string) {
	f.t.Helper()
	staged := f.stagedReceipt(path, marker)
	require.NoError(f.t, f.store.AtGeneration(0).SetContractBoundaryReceiptsContext(context.Background(), []graph.ContractBoundaryReceipt{staged}))
}

func (f *contractJobFixture) stagedReceipt(path, marker string) graph.ContractBoundaryReceipt {
	f.t.Helper()
	row, _, err := f.store.ContractBoundaryReceiptContext(context.Background(), "fixture", "", path)
	require.NoError(f.t, err)
	staged := *row
	staged.Accepted = false
	staged.Previous = nil
	staged.SourceFingerprint = contractInputHash([]byte(marker))
	return staged
}

// contractCountingReader is an instrumented core reader: every method of the
// reader interface and every checked door a contract job's reads reach the
// core through counts one call.
type contractCountingReader struct {
	graph.Reader
	count func()
}

func (r *contractCountingReader) GetNode(id string) *graph.Node {
	r.count()
	return r.Reader.GetNode(id)
}
func (r *contractCountingReader) GetNodeByQualName(q string) *graph.Node {
	r.count()
	return r.Reader.GetNodeByQualName(q)
}
func (r *contractCountingReader) FindNodesByName(name string) []*graph.Node {
	r.count()
	return r.Reader.FindNodesByName(name)
}
func (r *contractCountingReader) FindNodesByNameContaining(s string, limit int) []*graph.Node {
	r.count()
	return r.Reader.FindNodesByNameContaining(s, limit)
}
func (r *contractCountingReader) GetNodesByIDs(ids []string) map[string]*graph.Node {
	r.count()
	return r.Reader.GetNodesByIDs(ids)
}
func (r *contractCountingReader) GetFileNodes(path string) []*graph.Node {
	r.count()
	return r.Reader.GetFileNodes(path)
}
func (r *contractCountingReader) GetRepoNodes(repo string) []*graph.Node {
	r.count()
	return r.Reader.GetRepoNodes(repo)
}
func (r *contractCountingReader) GetOutEdges(id string) []*graph.Edge {
	r.count()
	return r.Reader.GetOutEdges(id)
}
func (r *contractCountingReader) GetInEdges(id string) []*graph.Edge {
	r.count()
	return r.Reader.GetInEdges(id)
}
func (r *contractCountingReader) GetInEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	r.count()
	return r.Reader.GetInEdgesByNodeIDs(ids)
}
func (r *contractCountingReader) GetOutEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	r.count()
	return r.Reader.GetOutEdgesByNodeIDs(ids)
}
func (r *contractCountingReader) AllNodes() []*graph.Node { r.count(); return r.Reader.AllNodes() }
func (r *contractCountingReader) AllEdges() []*graph.Edge { r.count(); return r.Reader.AllEdges() }
func (r *contractCountingReader) EdgesByKind(kind graph.EdgeKind) iter.Seq[*graph.Edge] {
	r.count()
	return r.Reader.EdgesByKind(kind)
}
func (r *contractCountingReader) NodesByKind(kind graph.NodeKind) iter.Seq[*graph.Node] {
	r.count()
	return r.Reader.NodesByKind(kind)
}
func (r *contractCountingReader) NodeCount() int { r.count(); return r.Reader.NodeCount() }
func (r *contractCountingReader) EdgeCount() int { r.count(); return r.Reader.EdgeCount() }
func (r *contractCountingReader) EdgeIdentityRevisions() int {
	r.count()
	return r.Reader.EdgeIdentityRevisions()
}
func (r *contractCountingReader) Stats() graph.GraphStats { r.count(); return r.Reader.Stats() }
func (r *contractCountingReader) RepoStats() map[string]graph.GraphStats {
	r.count()
	return r.Reader.RepoStats()
}

func (r *contractCountingReader) Unwrap() graph.Reader { r.count(); return r.Reader }

func (r *contractCountingReader) VisitNodesByNamesContext(ctx context.Context, names []string, yield func(*graph.Node) bool) error {
	r.count()
	return graph.VisitNodesByNamesContext(ctx, r.Reader, names, yield)
}

func (r *contractCountingReader) VisitNodesByNameContext(ctx context.Context, name string, yield func(*graph.Node) bool) error {
	r.count()
	return graph.VisitNodesByNameContext(ctx, r.Reader, name, yield)
}

func (r *contractCountingReader) SemanticBindingTypes(sites []graph.SemanticBindingSite) (map[graph.SemanticBindingSite]string, error) {
	r.count()
	if reader, ok := r.Reader.(graph.SemanticBindingTypeReader); ok {
		return reader.SemanticBindingTypes(sites)
	}
	return nil, nil
}

// contractLinkedWorktree is one linked checkout of the primary fixture
// repository: its own working tree, catalog rows and a route over sparse
// generations the production builder writes, with the production contract
// journal (receipts and input state under the checkout's actor).
type contractLinkedWorktree struct {
	f       *contractJobFixture
	root    string
	builder *SparseGenerationBuilder
	graphID string
	commit  int64
}

const contractLinkedCheckout = "linked"

func newContractLinkedWorktree(t *testing.T, f *contractJobFixture, files map[string]string, changed ...string) *contractLinkedWorktree {
	t.Helper()
	ctx := t.Context()
	w := &contractLinkedWorktree{f: f, root: t.TempDir(), graphID: GraphIDFor("fixture")}
	for name, text := range files {
		writeFile(t, filepath.Join(w.root, name), text)
	}
	w.builder = &SparseGenerationBuilder{Store: f.store, Registry: f.mi.registry, Config: f.mi.configMgr.GetRepoConfig("fixture").Index, Logger: zap.NewNop()}
	w.builder.SetContractCoreRuntime(ContractCoreRuntimeHooks{Published: func(context.Context, string, string) { f.announce() }})
	catalog := f.store.Catalog()
	require.NoError(t, catalog.UpsertRepositoryFamily(ctx, store_sqlite.RepositoryFamily{FamilyID: "family-linked", CommonDirIdentity: filepath.Join(f.root, ".git"), State: reconcile.FamilyStateReady, CreatedAt: 1, LastSeen: 1}))
	require.NoError(t, catalog.UpsertCheckout(ctx, store_sqlite.Checkout{CheckoutID: "primary", Incarnation: "inc-primary", FamilyID: "family-linked", RootPath: f.root, GitDir: filepath.Join(f.root, ".git"), AdminName: "primary",
		State: store_sqlite.CheckoutStateReady, DesiredMode: store_sqlite.CheckoutModeDedicated, EffectiveMode: store_sqlite.CheckoutModeDedicated, LastSeen: 1}))
	require.NoError(t, catalog.UpsertCheckout(ctx, store_sqlite.Checkout{CheckoutID: contractLinkedCheckout, Incarnation: "inc-linked", FamilyID: "family-linked", RootPath: w.root, GitDir: filepath.Join(f.root, ".git", "worktrees", "linked"), AdminName: "linked",
		State: store_sqlite.CheckoutStateReady, DesiredMode: store_sqlite.CheckoutModeAutomatic, EffectiveMode: store_sqlite.CheckoutModeAutomatic, LastSeen: 1}))
	require.NoError(t, catalog.UpsertDedicatedGraph(ctx, store_sqlite.DedicatedGraph{GraphID: w.graphID, OwnerCheckoutID: "primary", RepoPrefix: "fixture", FamilyID: "family-linked", IsPrimaryBase: true, State: reconcile.GraphStateReady}))
	w.commit = w.build(t, CommitLayerGenerationKind, 0, nil, changed...)
	w.route(t, w.commit, 0)
	return w
}

// build writes one sparse generation of the worktree's changed paths over
// base (the base corpus when 0) and publishes it.
func (w *contractLinkedWorktree) build(t *testing.T, kind string, base int64, view *graphview.RepoView, changed ...string) int64 {
	t.Helper()
	target, err := source.NewFilesystemSource(w.root)
	require.NoError(t, err)
	defer func() { _ = target.Close() }()
	changes := make([]LayerPathChange, 0, len(changed))
	for _, path := range changed {
		changes = append(changes, LayerPathChange{Path: path, Kind: LayerPathModified})
	}
	var layerBase LayerBase = w.f.store.AtGeneration(0)
	if view != nil {
		layerBase = commitLayerBase{Reader: view.Reader, cloneSources: view.GenerationSources(), cloneCorpusBase: w.f.store.AtGeneration(0)}
	}
	generation, _, err := w.builder.Build(t.Context(), BuildRequest{
		Identity: GenerationIdentity{OwnerKind: "dedicated_graph", GraphID: w.graphID, LayerID: fmt.Sprintf("linked-%s-%d", kind, base), CheckoutID: contractLinkedCheckout,
			GenerationKind: kind, BaseGenerationID: base, TreeOID: "tree-linked", ProvenanceCommitOID: "commit-linked", CreatedAt: time.Now().UnixNano()},
		Base: layerBase, Target: target, Changes: changes, RootPath: w.root, RepoPrefix: "fixture", WorkspaceID: "fixture", ProjectID: "fixture",
	})
	require.NoError(t, err)
	return generation
}

func (w *contractLinkedWorktree) route(t *testing.T, commit, dirty int64) {
	t.Helper()
	route, found, err := w.f.store.Catalog().GetCheckoutRoute(t.Context(), contractLinkedCheckout)
	require.NoError(t, err)
	next := store_sqlite.CheckoutRoute{CheckoutID: contractLinkedCheckout, GraphID: w.graphID, CommitGenerationID: commit, DirtyGenerationID: dirty, State: store_sqlite.RouteActive}
	if found {
		next.RouteEpoch = route.RouteEpoch
	}
	require.NoError(t, w.f.store.Catalog().UpsertCheckoutRoute(t.Context(), next))
}

// publishCleanDirty gives linked capture fixtures a real ready route without
// changing the commit's inputs or adding work to their existing scenarios.
func (w *contractLinkedWorktree) publishCleanDirty(t *testing.T, commit int64) int64 {
	t.Helper()
	ctx := t.Context()
	parent := w.generationView(t, commit)
	defer parent.Close()
	dirty := w.build(t, DirtyLayerGenerationKind, commit, parent)
	w.route(t, commit, dirty)
	route, found, err := w.f.store.Catalog().GetCheckoutRoute(ctx, contractLinkedCheckout)
	require.NoError(t, err)
	require.True(t, found && graphview.RouteReady(route))
	require.Equal(t, commit, route.CommitGenerationID)
	require.Equal(t, dirty, route.DirtyGenerationID)
	return dirty
}

func (w *contractLinkedWorktree) generationView(t *testing.T, generation int64) *graphview.RepoView {
	t.Helper()
	view, err := w.f.options.Materializer.MaterializeRefView(t.Context(), w.graphID, generation)
	require.NoError(t, err)
	t.Cleanup(view.Close)
	return view
}

func (w *contractLinkedWorktree) view(t *testing.T) *graphview.RepoView {
	t.Helper()
	view, err := w.f.options.Materializer.MaterializeCheckout(t.Context(), contractLinkedCheckout)
	require.NoError(t, err)
	t.Cleanup(view.Close)
	return view
}

// job captures the linked actor's current inputs through the production
// capture and runs one attachment job; contracts reads what it published.
func (w *contractLinkedWorktree) job(t *testing.T, view *graphview.RepoView, hooks *contractConvergenceHooks) (ContractFollowupReport, error) {
	t.Helper()
	return w.jobOf(t, view, contractLinkedCheckout, hooks)
}

// jobOf is job for a view of the given checkout, which is empty for a view of
// a commit.
func (w *contractLinkedWorktree) jobOf(t *testing.T, view *graphview.RepoView, checkout string, hooks *contractConvergenceHooks) (ContractFollowupReport, error) {
	t.Helper()
	ctx := t.Context()
	options := w.f.options
	inputs, err := options.Materializer.CaptureContractInputs(ctx, view, "fixture", checkout)
	require.NoError(t, err)
	require.True(t, inputs.State.Accepted)
	snapshot, targets, err := NewContractFollowupCapture(options)(ctx, view, inputs, "fixture", checkout)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	snapshot.Work = targets[0].Work
	_, payload, err := options.Store.BeginPayloadGeneration(ctx, store_sqlite.PayloadGenerationRequest{OwnerKind: "dedicated_graph", GraphID: "contract-linked", LayerID: "job-" + time.Now().Format(time.RFC3339Nano), GenerationKind: "contract_analysis", ConfigHash: "job-config", ExtractorVersions: `{"go":"1"}`, ResolverVersion: "contract-only", CreatedAt: time.Now().UnixNano()})
	require.NoError(t, err)
	req := ContractFollowupRequest{RebuildReason: ContractFollowupUnknownInterval, Snapshot: snapshot, Payload: payload, Catalog: targets[0].Catalog, Registry: options.Registry, Config: options.Config, RepoConfigs: snapshot.RepoConfigs, Leases: options.Materializer.Leases, Logger: zap.NewNop(), Yield: options.Yield,
		PublishedEpoch: w.f.epoch.Load, WaitPublished: w.f.waitPublished, convergenceHooks: hooks}
	return RunContractFollowup(ctx, req)
}

func (w *contractLinkedWorktree) contracts(t *testing.T, view *graphview.RepoView) map[string]*graph.Node {
	t.Helper()
	return w.contractsOf(t, view, contractLinkedCheckout)
}

func (w *contractLinkedWorktree) contractsOf(t *testing.T, view *graphview.RepoView, checkout string) map[string]*graph.Node {
	t.Helper()
	ctx := t.Context()
	inputs, err := w.f.options.Materializer.CaptureContractInputs(ctx, view, "fixture", checkout)
	require.NoError(t, err)
	analysis, err := w.f.options.Materializer.OpenContractAnalysisForInputs(ctx, view, inputs)
	require.NoError(t, err)
	defer analysis.Close()
	nodes, err := analysis.NodesByKindsContext(ctx, []graph.NodeKind{graph.KindContract})
	require.NoError(t, err)
	out := make(map[string]*graph.Node, len(nodes))
	for _, node := range nodes {
		out[node.ID] = node
	}
	return out
}

// contractJobDeadline is a job's yield that ends it once it has asked for
// longer than d: a job that asks again without waiting for a window to close
// spins instead of ending, and fails by name instead of hanging the package.
func contractJobDeadline(d time.Duration) func(context.Context) error {
	deadline := time.Now().Add(d)
	return func(ctx context.Context) error {
		if time.Now().After(deadline) {
			return fmt.Errorf("the job was still asking after %s", d)
		}
		return ctx.Err()
	}
}
