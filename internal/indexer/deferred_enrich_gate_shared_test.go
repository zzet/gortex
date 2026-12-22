package indexer

import (
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/search"
	"github.com/zzet/gortex/internal/semantic"
)

// spyEnrichProvider is a minimal semantic.Provider that records the repo
// prefixes runDeferredEnrich dispatched it against, and optionally reports a
// Partial result. It lets the gate tests observe enrichment dispatch without
// spawning a real language server.
type spyEnrichProvider struct {
	mu      sync.Mutex
	repos   []string
	files   []string
	partial bool
}

func (s *spyEnrichProvider) Name() string        { return "spy" }
func (s *spyEnrichProvider) Languages() []string { return []string{"go"} }
func (s *spyEnrichProvider) Available() bool     { return true }

func (s *spyEnrichProvider) EnrichRepo(_ graph.Store, repoPrefix, _ string) (*semantic.EnrichResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.repos = append(s.repos, repoPrefix)
	return &semantic.EnrichResult{Provider: "spy", Language: "go", Partial: s.partial}, nil
}

func (s *spyEnrichProvider) Enrich(g graph.Store, repoRoot string) (*semantic.EnrichResult, error) {
	return s.EnrichRepo(g, "", repoRoot)
}

// EnrichFile records the single-file dispatch a one-file frontier takes
// (EnrichFilesContext calls it directly rather than a repo-wide pass), and
// reports the same Partial disposition as the repo entry point so the
// deferral-ledger tests can drive both outcomes.
func (s *spyEnrichProvider) EnrichFile(_ graph.Store, _, filePath string) (*semantic.EnrichResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.files = append(s.files, filePath)
	return &semantic.EnrichResult{Provider: "spy", Language: "go", Partial: s.partial}, nil
}

func (s *spyEnrichProvider) Close() error { return nil }

func (s *spyEnrichProvider) invoked() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.repos...)
}

// enrichedFiles returns the file-scoped dispatches, the frontier equivalent of
// invoked().
func (s *spyEnrichProvider) enrichedFiles() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.files...)
}

func newSpyManager(spy *spyEnrichProvider) *semantic.Manager {
	mgr := semantic.NewManager(semantic.Config{Enabled: true}, zap.NewNop())
	mgr.RegisterProvider(spy)
	return mgr
}

// newEmptyMultiIndexer builds a MultiIndexer over an empty config so a test
// can drive its unexported per-repo dispatch helpers directly.
func newEmptyMultiIndexer(t *testing.T, g graph.Store) *MultiIndexer {
	t.Helper()
	tmpCfg := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{}
	pinRepoYAMLSlugs(gc)
	gc.SetConfigPath(tmpCfg)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(tmpCfg)
	require.NoError(t, err)
	return NewMultiIndexer(g, newTestRegistry(), search.NewNull(), cm, zap.NewNop())
}
