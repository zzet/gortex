package indexer

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/search"
	"go.uber.org/zap"
)

type currentReceiptParseSpy struct {
	parser.Extractor
	reads  atomic.Int64
	forbid atomic.Bool
	// fail, when set, answers a path with its error instead of parsing it.
	fail atomic.Pointer[func(path string) error]
}

func (s *currentReceiptParseSpy) Extract(path string, src []byte) (*parser.ExtractionResult, error) {
	return s.ExtractWithOptions(path, src, parser.ExtractionOptions{})
}

func (s *currentReceiptParseSpy) ExtractWithOptions(path string, src []byte, opts parser.ExtractionOptions) (*parser.ExtractionResult, error) {
	s.reads.Add(1)
	if fail := s.fail.Load(); fail != nil {
		if err := (*fail)(path); err != nil {
			return nil, err
		}
	}
	if s.forbid.Load() {
		return nil, errors.New("current accepted receipt must not be extracted again")
	}
	return parser.Extract(s.Extractor, path, src, opts)
}

func currentReceiptBaselineFixture(t *testing.T, helpers []string) (ContractFollowupCaptureOptions, *currentReceiptParseSpy, *Indexer, *graph.ContractBoundaryReceipt) {
	t.Helper()
	return currentReceiptBaselineFixtureWith(t, helpers, nil)
}

// currentReceiptBaselineFixtureWith also indexes extra files (relative path to
// source) next to routes.go.
func currentReceiptBaselineFixtureWith(t *testing.T, helpers []string, extra map[string]string) (ContractFollowupCaptureOptions, *currentReceiptParseSpy, *Indexer, *graph.ContractBoundaryReceipt) {
	t.Helper()
	ctx := t.Context()
	idx, store := newSQLiteIndexer(t)
	t.Cleanup(idx.Close)
	idx.SetRepoPrefix("fixture")
	opts := parser.NewExtractionOptions(helpers)
	idx.extractionOptions.Store(&opts)
	ext, ok := idx.registry.GetByLanguage("go")
	require.True(t, ok)
	spy := &currentReceiptParseSpy{Extractor: ext}
	idx.registry.Register(spy)
	root := t.TempDir()
	idx.initializeExtractionOptions(root)
	idx.extractionOptions.Store(&opts)
	writeFile(t, filepath.Join(root, "routes.go"), "package fixture\nconst route = \"/reused-current\"\nfunc register(router *Router) { router.GET(route, serve) }\nfunc serve() {}\n")
	for rel, content := range extra {
		writeFile(t, filepath.Join(root, rel), content)
	}
	backend, err := newPrimaryContractCoreStorageBackend(ctx, store, "fixture")
	require.NoError(t, err)
	idx.contractCoreInputs, err = newContractCoreInputJournal(ctx, backend)
	require.NoError(t, err)
	result, err := idx.IndexCtx(ctx, root)
	require.NoError(t, err)
	require.Empty(t, result.FailedFiles)
	original, known, err := store.ContractBoundaryReceiptContext(ctx, "fixture", "", "fixture/routes.go")
	require.NoError(t, err)
	require.True(t, known)
	require.True(t, original.Accepted)
	require.True(t, original.Scope.Unknown, "fresh current payload can carry historical unknown discovery scope")
	mi := NewMultiIndexer(store, idx.registry, search.NewNull(), nil, zap.NewNop())
	mi.repos["fixture"] = &RepoMetadata{RepoPrefix: "fixture", RootPath: root}
	mi.indexers["fixture"] = idx
	// A tracked Indexer runs on its MultiIndexer's lane, as SetRepoPrefix
	// attaches it in production; the header repair checks that attachment
	// before each baseline write.
	idx.attachRepositoryMutationCoordinator(mi.repositoryMutationCoordinator("fixture"))
	leases := graphview.NewLeaseManager()
	registration, err := leases.RegisterRawRepositoryOwnerPrepared(graphview.RawRepositoryOwner{RepoPrefix: "fixture", RootIdentity: root, Incarnation: t.Name()}, nil)
	require.NoError(t, err)
	_, err = leases.CaptureInitialRawRepositorySource(ctx, registration, "accepted-current-source")
	require.NoError(t, err)
	mi.SetOutputGenerationAuthority(NewOutputGenerationAuthority(leases))
	options := ContractFollowupCaptureOptions{Context: ctx, Store: store, Materializer: &graphview.Materializer{Store: store, Catalog: store.Catalog(), Leases: leases}, MultiIndexer: mi, Registry: idx.registry, Config: idx.config, Logger: zap.NewNop(), Yield: func(ctx context.Context) error { return ctx.Err() }}
	spy.reads.Store(0)
	return options, spy, idx, original
}

// Removing only the optional accepted AST leaves normal core extraction
// usable, but makes the checked Go boundary collector refuse a certificate.
type coreOnlyGoExtractor struct{ parser.Extractor }

func (e coreOnlyGoExtractor) Extract(path string, source []byte) (*parser.ExtractionResult, error) {
	result, err := e.Extractor.Extract(path, source)
	if result != nil {
		result.ReleaseTree()
	}
	return result, err
}
