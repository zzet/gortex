package semantic

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

// TestEnrichAllRunsAMultiLanguageProviderOnce pins that a provider listed for
// two languages, both present in the repository, enriches it once. A SCIP
// indexer entry for [c, cpp] compiles the whole repository on every run, and
// one run already covers both languages.
func TestEnrichAllRunsAMultiLanguageProviderOnce(t *testing.T) {
	provider := &rootRecordingProvider{name: "scip-c", langs: []string{"c", "cpp"}}
	mgr := NewManager(Config{
		Enabled: true,
		Providers: []ProviderConfig{
			{Name: "scip-c", Languages: []string{"c", "cpp"}, Priority: 1, Enabled: true},
		},
	}, zap.NewNop())
	mgr.RegisterProvider(provider)

	g := &checkoutCensusStore{
		Store: newMarkerStore(t),
		rows: []graph.RepoLanguageFileCount{
			{RepoPrefix: checkoutRepo, FilePath: "src/lib.c", Language: "c", Count: 40},
			{RepoPrefix: checkoutRepo, FilePath: "src/app.cpp", Language: "cpp", Count: 40},
		},
	}

	_, _, err := mgr.EnrichAll(g, map[string]string{checkoutRepo: "/family/a"}, EnrichOptions{})
	require.NoError(t, err)
	require.Equal(t, []string{"/family/a"}, provider.enriched(),
		"a provider serving both languages must run once per repository")
}
