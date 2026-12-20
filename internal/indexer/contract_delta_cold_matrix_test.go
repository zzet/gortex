//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// Keep ordinary CI small. The acceptance-tagged Cartesian matrix and seeded
// campaign use the same full-payload oracle, with no elapsed-time assertions.
func TestContractDeltaColdPayloadMatrix(t *testing.T) {
	fixtures := contractColdMatrixFixtures()
	for _, cell := range []struct {
		fixture         int
		path, operation string
	}{
		{0, "server.go", "value_or_owner"},
		{0, "client.go", "remove"},
		{1, "config.go", "comment"},
		{1, "config.go", "new_function"},
		{2, "config.ts", "value_or_owner"},
		{2, "config.ts", "add"},
		{3, "Clocks.java", "value_or_owner"},
		{3, "OrderService.java", "comment"},
	} {
		row := fixtures[cell.fixture]
		t.Run(fmt.Sprintf("%s/%s/%s", row.name, cell.path, cell.operation), func(t *testing.T) {
			runContractColdMatrixCell(t, row, cell.path, cell.operation)
		})
	}
}

// A failure envelope must remove the old output, and repair must restore the
// full owners/bridges/shapes/search payload, not only its canonical contract.
func TestContractDeltaColdPayloadFailureRepair(t *testing.T) {
	row := contractColdMatrixFixtures()[0]
	files := maps.Clone(row.files)
	f := newContractJobFixtureWithRegistry(t, files, contractColdMatrixRegistry())
	var cache *contractDeltaCache
	runCachedContractFixture(t, f, &cache)
	contractColdMatrixPremise(t, f, row)
	before := contractColdMatrixRead(t, f)
	for _, failing := range []bool{true, false} {
		text := row.files["server.go"]
		if failing {
			text += "\n// EXTRACT_FAIL\n"
		}
		// The real incremental door publishes its deterministic failed-source
		// envelope. It reports failure, so do not use f.save's success guard.
		contractColdMatrixSaveFailure(t, f, "server.go", text, failing)
		receipt, _, err := f.store.ContractBoundaryReceiptContext(t.Context(), "fixture", "", "fixture/server.go")
		require.NoError(t, err)
		require.Equal(t, failing, contractReceiptIsFailureEnvelope(receipt))
		report := runCachedContractFixture(t, f, &cache)
		require.Equal(t, viewmetrics.ContractModeDelta, report.Mode)
		require.Equal(t, ContractFollowupChangedBoundary, report.RebuildReason)
		files["server.go"] = text
		if failing {
			// Initial-index fixture setup refuses failed files. Build a fresh
			// independent core, apply the same failed source through its real
			// journal, then run its FIRST analysis job without P. Keep the
			// failed file and its envelope in the census, rather than treating
			// failure as deletion or borrowing the incremental actor's core.
			coldFiles := maps.Clone(files)
			delete(coldFiles, "server.go")
			cold := newContractJobFixtureWithRegistry(t, coldFiles, contractColdMatrixRegistry())
			contractColdMatrixSaveFailure(t, cold, "server.go", text, true)
			coldReport, err := cold.job(nil, nil)
			require.NoError(t, err)
			require.True(t, coldReport.Published)
			require.Equal(t, viewmetrics.ContractModeCold, coldReport.Mode)
			require.Equal(t, contractColdMatrixRead(t, cold), contractColdMatrixRead(t, f))
		} else {
			require.Equal(t, contractColdMatrixCold(t, files), contractColdMatrixRead(t, f))
		}
		if failing {
			require.NotEqual(t, before, contractColdMatrixRead(t, f))
		} else {
			require.Equal(t, before, contractColdMatrixRead(t, f))
		}
	}
}

func contractColdMatrixSaveFailure(t *testing.T, f *contractJobFixture, name, text string, failing bool) {
	t.Helper()
	path := filepath.Join(f.root, name)
	writeFile(t, path, text)
	future := time.Now().Add(time.Duration(f.epoch.Load()+1) * time.Minute)
	require.NoError(t, os.Chtimes(path, future, future))
	_, err := f.mi.IncrementalReindexRepo("fixture", []string{path})
	if !failing {
		require.NoError(t, err)
	}
	receipt, _, err := f.store.ContractBoundaryReceiptContext(t.Context(), "fixture", "", "fixture/"+name)
	require.NoError(t, err)
	require.NotNil(t, receipt)
	require.True(t, receipt.Accepted)
	require.Equal(t, failing, contractReceiptIsFailureEnvelope(receipt))
}

// Spring consumer membership changes the derived call payload even though the
// consumer file owns no provider contract of its own.
func TestContractDeltaSpringConsumerMembershipEqualsCold(t *testing.T) {
	for _, operation := range []string{"remove", "add"} {
		t.Run(operation, func(t *testing.T) {
			runContractColdMatrixCell(t, contractColdMatrixFixtures()[3], "OrderService.java", operation)
		})
	}
}
