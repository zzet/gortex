package indexer

import (
	"testing"

	"github.com/zzet/gortex/internal/semantic"
)

// semanticChainFixtureProduct is semanticChainFixture without its three
// overrides: the product's compiler load, the default admission floor and the
// default compaction quiet period.
func semanticChainFixtureProduct(t *testing.T, tree map[string]string) (*coordinatorFixture, *CheckoutCoordinator, *semantic.Manager) {
	t.Helper()
	mgr := goTypesManager(t)
	f := newCoordinatorFixtureIndexedBy(t, tree, builderIndexSemantic(mgr))
	builder := builderNewBuilder(f.store)
	builder.Semantic = mgr
	builder.wholeModuleCompilerLoad = false
	c := f.inertCoordinator(t, CheckoutCoordinatorConfig{Builder: builder})
	return f, c, mgr
}
