//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func TestContractPositiveNameRouteUpdateUsesCurrentProofAndEqualsCold(t *testing.T) {
	boundary := `package fixture
func boundary(r Router) { r.GET(RoutePath,users);r.GET("/boundary-initial",users) }
`
	files := map[string]string{"routes.go": jobRoutes, "consts.go": jobConsts, "helper.go": jobHelper, "boundary.go": boundary}
	f := newContractJobFixture(t, files)
	w := newContractLinkedWorktree(t, f, files, "boundary.go")
	// Real dedicated positive base: copy all fixture source rows and receipts
	// through the existing production primitive, then publish it normally.
	rootID, _, err := f.store.BeginPayloadGeneration(t.Context(), store_sqlite.PayloadGenerationRequest{OwnerKind: "dedicated_graph", GraphID: w.graphID, LayerID: "positive-root", CheckoutID: "primary", TreeOID: "tree-linked", GenerationKind: dedicatedGenerationKind, CreatedAt: time.Now().UnixNano()})
	require.NoError(t, err)
	_, err = f.store.CopyPayloadGeneration(t.Context(), 0, rootID, "fixture")
	require.NoError(t, err)
	require.NoError(t, f.store.Catalog().PublishViewGeneration(t.Context(), rootID, time.Now().UnixNano()))
	w.route(t, rootID, 0)
	rootView := w.view(t)
	w.commit = w.positiveBuild(t, CommitLayerGenerationKind, rootID, rootView)
	w.route(t, w.commit, 0)
	commitView := w.view(t)
	var cache *contractDeltaCache
	w.cachedPositiveJob(t, commitView, &cache)
	require.NotNil(t, cache.names, "actual positive capture must retain a bounded owned projection")
	require.NotEmpty(t, cache.names.answers, "baseline must certify actual physical name answers")
	// The first sparse route owns the path; the second edit retains exactly the
	// same hiding predicate while changing its route bytes/accepted input key.
	boundary = strings.Replace(boundary, "boundary-initial", "boundary-first", 1)
	files["boundary.go"] = boundary
	writeFile(t, filepath.Join(w.root, "boundary.go"), boundary)
	dirty := w.positiveBuild(t, DirtyLayerGenerationKind, w.commit, commitView, "boundary.go")
	w.route(t, w.commit, dirty)
	first := w.view(t)
	w.cachedPositiveJob(t, first, &cache)
	boundary = strings.Replace(boundary, "boundary-first", "boundary-next", 1)
	files["boundary.go"] = boundary
	writeFile(t, filepath.Join(w.root, "boundary.go"), boundary)
	next := w.positiveBuild(t, DirtyLayerGenerationKind, dirty, first, "boundary.go")
	w.route(t, w.commit, next)
	current := w.view(t)
	report := w.cachedPositiveJob(t, current, &cache)
	require.Positive(t, report.NameProjectionValueHits, "unchanged exact name answers must use current selected proof, not whole physical replay")
	require.Equal(t, contractMeta(coldContracts(t, files)), contractMeta(w.contracts(t, current)))
	require.LessOrEqual(t, cache.retainedBytes, contractDeltaCacheBudget)
}
