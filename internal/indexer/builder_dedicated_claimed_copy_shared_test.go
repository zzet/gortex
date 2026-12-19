package indexer

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

// copyProbeCall is one invocation of the row-level generation copy.
type copyProbeCall struct {
	From       int64
	To         int64
	RepoPrefix string
}

// copyProbe stands in for the store-side row-level copy primitive.
//
// It performs a REAL copy through the store's own generation handles — the
// destination generation ends up carrying generation zero's rows — so the
// assertions below are about the payload that actually landed rather than
// about a recorded intention. The production primitive does the same move in
// SQL across every generation-keyed table; this one moves what this package
// can reach, which is enough for the route, the masks and the composed view.
type copyProbe struct {
	mu    sync.Mutex
	store *store_sqlite.Store
	calls []copyProbeCall
	fail  error

	// bulk, when set, is sampled at the moment the copy runs. That is what
	// turns "the bracket was opened once" into "the bracket was open AROUND
	// THE WRITE", which is the property the window exists for.
	bulk           *bulkLoadProbe
	openDuringCopy []bool
}

func (c *copyProbe) CopyPayloadGeneration(ctx context.Context, from, to int64, repoPrefix string) (GenerationCopyCounts, error) {
	c.mu.Lock()
	c.calls = append(c.calls, copyProbeCall{From: from, To: to, RepoPrefix: repoPrefix})
	if c.bulk != nil {
		c.openDuringCopy = append(c.openDuringCopy, c.bulk.isOpen())
	}
	fail := c.fail
	c.mu.Unlock()
	if fail != nil {
		return GenerationCopyCounts{}, fail
	}
	source := c.store.AtGeneration(from)
	destination, err := c.store.AtManagedGeneration(to)
	if err != nil {
		return GenerationCopyCounts{}, err
	}
	nodes, edges := source.GetRepoNodes(repoPrefix), source.GetRepoEdges(repoPrefix)
	if err := destination.AddBatchChecked(nodes, edges); err != nil {
		return GenerationCopyCounts{}, err
	}
	metas, err := source.FileMetasForRepo(repoPrefix)
	if err != nil {
		return GenerationCopyCounts{}, err
	}
	if err := destination.SetFileMetas(repoPrefix, metas); err != nil {
		return GenerationCopyCounts{}, err
	}
	return GenerationCopyCounts{
		Nodes: int64(len(nodes)), Edges: int64(len(edges)),
		Rows: int64(len(nodes) + len(edges) + len(metas)),
	}, nil
}

// bulkLoadProbe records the generation-scoped bulk-load bracket. Its shape is
// *store_sqlite.Store's own: a compile-time assertion below keeps the two from
// drifting, because the production wiring is an optional interface assertion
// and a drifted signature would silently stop taking the window.
type bulkLoadProbe struct {
	mu     sync.Mutex
	begun  []int64
	ended  int
	open   bool
	refuse bool
	fail   error

	// contended counts the asks that arrived while a window was already open.
	// It is the ownership witness the begin/end totals cannot be: a follower
	// that wins the window refuses the leader instead, and the totals stay
	// 1 begin / 1 close either way. Zero contention is the exact statement of
	// "only the flight leader ever asks", which is what taking the bracket
	// inside the leader-only payload preparation buys.
	contended int
}

func (p *bulkLoadProbe) BeginGenerationBulkLoad(generationID int64) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fail != nil {
		return false, p.fail
	}
	if p.refuse {
		return false, nil
	}
	if p.open {
		// The store refuses a second window while one is open rather than
		// failing (bulk_load.go: `if s.bulkConn != nil … return false, nil`).
		// A probe that handed out two would hide a caller that opened one.
		p.contended++
		return false, nil
	}
	p.begun = append(p.begun, generationID)
	p.open = true
	return true, nil
}

func (p *bulkLoadProbe) EndGenerationBulkLoad() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ended++
	p.open = false
	return nil
}

func (p *bulkLoadProbe) isOpen() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.open
}

func (p *bulkLoadProbe) counts() ([]int64, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]int64(nil), p.begun...), p.ended
}

// contentions reports how many asks were refused because a window was already
// open.
func (p *bulkLoadProbe) contentions() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.contended
}

// The production path resolves the bracket by asserting *store_sqlite.Store
// against GenerationBulkLoader. These assertions are what make that binding a
// build-time fact instead of a runtime hope.
var (
	_ GenerationBulkLoader = (*bulkLoadProbe)(nil)
	_ GenerationBulkLoader = (*store_sqlite.Store)(nil)
)

// claimedCopyFixture is the private claimed-base fixture with an observed
// logger, so the route the build took can be read off the production log line
// rather than inferred from a side effect.
func claimedCopyFixture(t *testing.T) (*SparseGenerationBuilder, dedicatedBuilderFixtureRequest, store_sqlite.DedicatedBaseBuildClaim, *observer.ObservedLogs) {
	t.Helper()
	builder, request, claim := privateClaimedDedicatedFixture(t)
	core, logs := observer.New(zap.InfoLevel)
	builder.Logger = zap.New(core)
	return builder, request, claim, logs
}

// indexGenerationZero indexes the checkout into the mutable working-copy view
// exactly as a cold daemon start does, which is what gives generation zero its
// payload AND its repo_index_state provenance row.
func indexGenerationZero(t *testing.T, builder *SparseGenerationBuilder, request dedicatedBuilderFixtureRequest) {
	t.Helper()
	cold := builder.Store.AtGeneration(0)
	idx := New(cold, builder.Registry, builder.Config, builder.Logger)
	idx.SetRepoPrefix(request.RepoPrefix)
	idx.SetWorkspaceID(request.WorkspaceID)
	idx.SetProjectID(request.ProjectID)
	_, err := idx.IndexCtx(context.Background(), request.RootPath)
	idx.Close()
	if err != nil {
		t.Fatalf("index generation zero: %v", err)
	}
	if nodes := cold.GetRepoNodes(request.RepoPrefix); len(nodes) == 0 {
		t.Fatal("generation zero indexed nothing; the fixture is not a positive control")
	}
}

// claimedRoute reads back the route the build logged.
func claimedRoute(t *testing.T, logs *observer.ObservedLogs) (string, string) {
	t.Helper()
	entries := logs.FilterMessage("claimed dedicated base source plan").All()
	if len(entries) != 1 {
		t.Fatalf("want exactly one source-plan log line, got %d", len(entries))
	}
	fields := entries[0].ContextMap()
	route, _ := fields["route"].(string)
	reason, _ := fields["reason"].(string)
	return route, reason
}

// claimedBasePayload renders every persisted node and edge field of a composed
// view. Node counts are explicitly NOT the oracle: resolved targets, locations,
// signatures, provenance and the semantic columns all ride on this string.
func claimedBasePayload(reader graph.Reader) ([]string, []string) {
	var nodes, edges []string
	for _, node := range reader.AllNodes() {
		nodes = append(nodes, renderClaimedNode(node))
	}
	for _, edge := range reader.AllEdges() {
		edges = append(edges, fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%d\x00%s\x00%s\x00%g\x00%s\x00%v\x00%s",
			edge.From, edge.To, edge.Kind, edge.FilePath, edge.Line,
			edge.Origin, edge.ConfidenceLabel, edge.Confidence, edge.Tier, edge.CrossRepo,
			claimedBaseMeta(edge.Meta)))
	}
	sort.Strings(nodes)
	sort.Strings(edges)
	return nodes, edges
}

// renderClaimedNode renders every persisted node field.
func renderClaimedNode(node *graph.Node) string {
	return fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%s\x00%d\x00%d\x00%d\x00%d\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s",
		node.ID, node.Kind, node.Name, node.QualName, node.FilePath,
		node.StartLine, node.EndLine, node.StartColumn, node.EndColumn,
		node.Language, node.RepoPrefix, node.WorkspaceID, node.ProjectID, node.Origin,
		claimedBaseMeta(node.Meta))
}

// claimedBaseMeta renders a metadata map deterministically so it can ride on
// the payload comparison instead of being excluded from it.
func claimedBaseMeta(meta map[string]any) string {
	if len(meta) == 0 {
		return ""
	}
	keys := make([]string, 0, len(meta))
	for key := range meta {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, key := range keys {
		fmt.Fprintf(&b, "%s=%v;", key, meta[key])
	}
	return b.String()
}

// materializeClaimedBase opens the published base as its own composed view.
func materializeClaimedBase(t *testing.T, builder *SparseGenerationBuilder, graphID string, generationID int64) *graphview.RepoView {
	t.Helper()
	materializer := &graphview.Materializer{
		Store: builder.Store, Catalog: builder.Store.Catalog(), Leases: graphview.NewLeaseManager(),
	}
	view, err := materializer.MaterializeRefView(context.Background(), graphID, generationID)
	if err != nil {
		t.Fatalf("materialize claimed base %d: %v", generationID, err)
	}
	t.Cleanup(func() { view.Close() })
	return view
}

// buildClaimedBase runs one claimed initial base to publication and adoption.
func buildClaimedBase(t *testing.T, builder *SparseGenerationBuilder, request ClaimedDedicatedBaseRequest) int64 {
	t.Helper()
	id, _ := buildClaimedBaseWithReport(t, builder, request)
	return id
}

// buildClaimedBaseWithReport is buildClaimedBase plus the report the build
// produced, for the assertions that are about what the build SAID it did.
func buildClaimedBaseWithReport(t *testing.T, builder *SparseGenerationBuilder, request ClaimedDedicatedBaseRequest) (int64, BuildReport) {
	t.Helper()
	ctx := context.Background()
	id, report, err := builder.BuildClaimedDedicatedBase(ctx, request)
	if err != nil {
		t.Fatalf("build claimed base: %v", err)
	}
	if report.Coalesced {
		t.Fatal("a freshly allocated reservation reported reuse")
	}
	if _, err := builder.Store.Catalog().AdoptDedicatedBaseGeneration(ctx,
		store_sqlite.AdoptDedicatedBaseGenerationRequest{Claim: request.Claim}); err != nil {
		t.Fatalf("adopt claimed base %d: %v", id, err)
	}
	return id, report
}

// assertGenerationZeroMatchesTheReservedExtractors is a fixture-integrity
// check for every POSITIVE copy-route test.
//
// The route now proves generation zero's rows were produced by the extractor
// versions the reservation claims. If the fixture's identity ever drifts from
// the string an index pass writes, every positive test in this file would
// silently become a version-mismatch refusal test that still passes its own
// assertions about refusing. This fails loudly instead.
func assertGenerationZeroMatchesTheReservedExtractors(t *testing.T, builder *SparseGenerationBuilder, request dedicatedBuilderFixtureRequest) {
	t.Helper()
	state := generationZeroIndexState(t, builder, request)
	if state.ExtractorVersions == "" {
		t.Fatal("generation zero recorded no extractor versions; the copy route can no longer be admitted")
	}
	if state.ExtractorVersions != request.Identity.ExtractorVersions {
		t.Fatalf("the fixture reserves extractor versions %q while an index pass records %q; "+
			"every positive copy-route assertion in this file would be testing a refusal",
			request.Identity.ExtractorVersions, state.ExtractorVersions)
	}
}

// generationZeroIndexState reads the working-copy view's own freshness row.
func generationZeroIndexState(t *testing.T, builder *SparseGenerationBuilder, request dedicatedBuilderFixtureRequest) graph.RepoIndexState {
	t.Helper()
	state, found, err := builder.Store.AtGeneration(0).GetRepoIndexState(request.RepoPrefix)
	if err != nil || !found {
		t.Fatalf("generation zero has no index state: found=%v err=%v", found, err)
	}
	return state
}

// setGenerationZeroIndexState rewrites the working-copy view's freshness row,
// which is how a provenance hazard is staged without touching the tree.
func setGenerationZeroIndexState(t *testing.T, builder *SparseGenerationBuilder, state graph.RepoIndexState) {
	t.Helper()
	writer, ok := graph.Store(builder.Store.AtGeneration(0)).(graph.RepoIndexStateWriter)
	if !ok {
		t.Fatal("the fixture store cannot write repo_index_state; the provenance clauses cannot be staged")
	}
	if err := writer.SetRepoIndexState(state); err != nil {
		t.Fatalf("restate generation zero's index state: %v", err)
	}
}

// gitInFixture runs git in a fixture checkout with the same hermetic
// environment privateDedicatedBuilderFixture uses.
func gitInFixture(t *testing.T, root string) func(args ...string) string {
	t.Helper()
	return func(args ...string) string {
		t.Helper()
		out, err := rawGitInFixture(t, root, args...)
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return out
	}
}

// rawGitInFixture is gitInFixture without the fatal: it returns git's own
// verdict, for the cases that are ABOUT git failing.
func rawGitInFixture(t *testing.T, root string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), "git", args...)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1")
	cmd.Env = append(cmd.Env, privateGitIdentityEnv...)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}
