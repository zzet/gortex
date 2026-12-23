package indexer

import (
	"context"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

// closureCase is one built commit layer: the two trees, the report, and both
// halves of the differential.
type closureCase struct {
	store    *store_sqlite.Store
	report   BuildReport
	composed graph.Reader
	flat     graph.Reader
}

// buildClosureCase commits treeA, indexes it as the base corpus, commits treeB
// over it, and builds the commit layer spanning the two.
func buildClosureCase(t *testing.T, treeA, treeB map[string]string) closureCase {
	t.Helper()
	return buildClosureCaseWithEvidenceFailure(t, treeA, treeB, "")
}

// buildClosureCaseWithEvidenceFailure forces the target-side semantic probe for
// failEvidencePath to miss once. The generation pass reads the same source
// successfully afterwards, producing the legacy full-reverse closure for an
// apples-to-apples parity comparison with the optimized closure.
func buildClosureCaseWithEvidenceFailure(
	t *testing.T,
	treeA, treeB map[string]string,
	failEvidencePath string,
) closureCase {
	t.Helper()
	builderIsolateGit(t)
	dir := builderTempDir(t, "repo")
	builderGit(t, dir, "init", "--initial-branch=main")
	builderWriteTree(t, dir, treeA)
	builderGit(t, dir, "add", "-A")
	builderGit(t, dir, "commit", "-m", "A")
	baseTree := builderGit(t, dir, "rev-parse", "HEAD^{tree}")

	store := builderOpenStore(t, "base")
	builderIndex(t, store, dir)

	builderWriteTree(t, dir, treeB)
	builderGit(t, dir, "add", "-A")
	builderGit(t, dir, "commit", "-m", "B")
	targetTree := builderGit(t, dir, "rev-parse", "HEAD^{tree}")
	commitOID := builderGit(t, dir, "rev-parse", "HEAD")

	builder := builderNewBuilder(store)
	var (
		generationID int64
		report       BuildReport
		err          error
	)
	if failEvidencePath == "" {
		generationID, report, err = builder.BuildCommitLayer(context.Background(), CommitLayerRequest{
			Identity: GenerationIdentity{
				OwnerKind:           "dedicated_graph",
				GraphID:             "graph-closure",
				LayerID:             "layer-" + targetTree,
				CheckoutID:          "checkout-closure",
				ProvenanceCommitOID: commitOID,
			},
			Base:          store,
			RepoDir:       dir,
			BaseTreeOID:   baseTree,
			TargetTreeOID: targetTree,
			RootPath:      dir,
			RepoPrefix:    builderRepoPrefix,
			WorkspaceID:   builderRepoPrefix,
			ProjectID:     builderRepoPrefix,
		})
	} else {
		changes, diffErr := diffTreeChanges(context.Background(), dir, baseTree, targetTree)
		if diffErr != nil {
			t.Fatalf("diffTreeChanges: %v", diffErr)
		}
		target, sourceErr := source.NewGitTreeSource(context.Background(), dir, targetTree)
		if sourceErr != nil {
			t.Fatalf("NewGitTreeSource: %v", sourceErr)
		}
		defer target.Close() //nolint:errcheck // read-only test source
		generationID, report, err = builder.Build(context.Background(), BuildRequest{
			Identity: GenerationIdentity{
				OwnerKind:           "dedicated_graph",
				GraphID:             "graph-closure",
				LayerID:             "layer-" + targetTree,
				CheckoutID:          "checkout-closure",
				GenerationKind:      CommitLayerGenerationKind,
				TreeOID:             targetTree,
				ProvenanceCommitOID: commitOID,
			},
			Base:        store,
			Target:      &failFirstOpenSource{ContentSource: target, path: failEvidencePath},
			Changes:     changes,
			RootPath:    dir,
			RepoPrefix:  builderRepoPrefix,
			WorkspaceID: builderRepoPrefix,
			ProjectID:   builderRepoPrefix,
		})
	}
	if err != nil {
		t.Fatalf("BuildCommitLayer: %v", err)
	}
	if report.ClosureTruncated {
		t.Fatalf("closure truncated at %d files — not what this case is about", report.ClosureCap)
	}

	flat := builderOpenStore(t, "flat")
	builderIndex(t, flat, dir)
	return closureCase{
		store:    store,
		report:   report,
		composed: builderComposed(t, store, generationID),
		flat:     flat,
	}
}

type failFirstOpenSource struct {
	source.ContentSource
	path   string
	failed bool
}

func (s *failFirstOpenSource) Open(path string) (io.ReadCloser, source.FileMeta, error) {
	if path == s.path && !s.failed {
		s.failed = true
		return nil, source.FileMeta{}, errors.New("synthetic target-evidence read failure")
	}
	return s.ContentSource.Open(path)
}

// assertClosureCarries requires every named path to be in the closure — the
// files the walk had to discover, spelled repo-relative.
func assertClosureCarries(t *testing.T, report BuildReport, paths ...string) {
	t.Helper()
	for _, want := range paths {
		if !slices.Contains(report.ClosurePaths, want) {
			t.Errorf("the closure does not carry %q; it carries %v", want, report.ClosurePaths)
		}
	}
}

// closureFixtureTypes is the type file every case below is written against. A
// repository-local type keeps the resolver from minting a pathless stub, which
// is a composition gap of its own and not what these cases are about.
const closureFixtureTypes = `package fixture

type Options struct{}

type Result struct{}
`

// assertProducerState requires the build to have declared producer in state,
// for a reason naming want.
func assertProducerState(
	t *testing.T,
	report BuildReport,
	producer string,
	state store_sqlite.ProducerState,
	reason string,
) {
	t.Helper()
	for _, row := range report.Producers {
		if row.Producer != producer {
			continue
		}
		if row.State != state {
			t.Errorf("%s is %q, want %q", producer, row.State, state)
		}
		if !strings.Contains(row.Reason, reason) {
			t.Errorf("%s reason %q does not say %q", producer, row.Reason, reason)
		}
		return
	}
	t.Errorf("the build declared nothing for %q: %v", producer, report.Producers)
}

// TestClosureTruncationNarrowsProducers pins what a cut closure says about
// itself. The cap is set below the number of files the walk would take, so the
// generation is knowingly missing files it should have re-derived: the build
// publishes anyway and narrows the two producers whose completeness the cut
// actually costs — local resolution, and the incoming-edge index that a
// dependent past the cap would have contributed to.
type closurePlanningBase struct {
	LayerBase
	fileNodeCalls  int
	inEdgeCalls    int
	outEdgeCalls   int
	nodeCalls      int
	afterFileNodes func()
	afterInEdges   func()
	afterOutEdges  func()
	afterNodes     func()
}

func (b *closurePlanningBase) GetFileNodesByPaths(paths []string) map[string][]*graph.Node {
	b.fileNodeCalls++
	nodes := b.LayerBase.GetFileNodesByPaths(paths)
	if b.afterFileNodes != nil {
		b.afterFileNodes()
	}
	return nodes
}

func (b *closurePlanningBase) GetInEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	b.inEdgeCalls++
	edges := b.LayerBase.GetInEdgesByNodeIDs(ids)
	if b.afterInEdges != nil {
		b.afterInEdges()
	}
	return edges
}

func (b *closurePlanningBase) GetOutEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	b.outEdgeCalls++
	edges := b.LayerBase.GetOutEdgesByNodeIDs(ids)
	if b.afterOutEdges != nil {
		b.afterOutEdges()
	}
	return edges
}

func (b *closurePlanningBase) GetNodesByIDs(ids []string) map[string]*graph.Node {
	b.nodeCalls++
	nodes := b.LayerBase.GetNodesByIDs(ids)
	if b.afterNodes != nil {
		b.afterNodes()
	}
	return nodes
}

func (b *closurePlanningBase) calls() int {
	return b.fileNodeCalls + b.inEdgeCalls + b.outEdgeCalls + b.nodeCalls
}

type semanticPlanningSource struct {
	files  map[string]source.FileMeta
	bodies map[string]string
}

func (s semanticPlanningSource) Open(path string) (io.ReadCloser, source.FileMeta, error) {
	meta, ok := s.files[path]
	if !ok {
		return nil, source.FileMeta{}, source.ErrNotInSource
	}
	return io.NopCloser(strings.NewReader(s.bodies[path])), meta, nil
}

func (s semanticPlanningSource) Stat(path string) (source.FileMeta, error) {
	meta, ok := s.files[path]
	if !ok {
		return source.FileMeta{}, source.ErrNotInSource
	}
	return meta, nil
}

func (s semanticPlanningSource) Walk(ctx context.Context, yield func(source.FileMeta) error) error {
	for _, meta := range s.files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := yield(meta); err != nil {
			return err
		}
	}
	return nil
}

func (semanticPlanningSource) Identity() string { return "semantic-planning" }
func (semanticPlanningSource) Close() error     { return nil }

func benchmarkSemanticReverseFanoutFixture(fileCount int) (*SparseGenerationBuilder, *closurePlanningBase, BuildRequest) {
	const (
		repo     = "bench"
		seedRel  = "seed.go"
		seedPath = repo + "/" + seedRel
		body     = "package fixture\n\nfunc Seed() {}\n"
	)
	extractor := languages.NewGoExtractor()
	registry := parser.NewRegistry()
	registry.Register(extractor)
	result, err := safeExtractWithOptions(extractor, seedPath, []byte(body), parser.ExtractionOptions{})
	if err != nil {
		panic(err)
	}
	baseGraph := graph.New()
	seedID := ""
	for _, node := range result.Nodes {
		baseGraph.AddNode(node)
		if node != nil && node.Name == "Seed" && node.Kind == graph.KindFunction {
			seedID = node.ID
		}
	}
	for _, edge := range result.Edges {
		baseGraph.AddEdge(edge)
	}
	if result.Tree != nil {
		result.Tree.Close()
	}
	if seedID == "" {
		panic("Go extraction did not produce Seed")
	}
	files := map[string]source.FileMeta{
		seedRel: {Path: seedRel, Size: int64(len(body))},
	}
	for i := 0; i < fileCount; i++ {
		rel := "dependent_" + strconv.Itoa(i) + ".go"
		graphPath := repo + "/" + rel
		id := graphPath + "::Dependent"
		files[rel] = source.FileMeta{Path: rel, Size: 16}
		baseGraph.AddNode(&graph.Node{
			ID: id, Name: "Dependent", Kind: graph.KindFunction,
			FilePath: graphPath, RepoPrefix: repo,
		})
		baseGraph.AddEdge(&graph.Edge{
			From: id, To: seedID, Kind: graph.EdgeCalls, FilePath: graphPath,
		})
	}
	base := &closurePlanningBase{LayerBase: baseGraph}
	builder := &SparseGenerationBuilder{Registry: registry, Logger: zap.NewNop()}
	builder.Config.AffectedByReresolveMax = fileCount + 1
	return builder, base, BuildRequest{
		Base: base,
		Target: semanticPlanningSource{
			files:  files,
			bodies: map[string]string{seedRel: body},
		},
		RepoPrefix: repo,
	}
}
