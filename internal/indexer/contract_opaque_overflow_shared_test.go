package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func opaqueTestReceipt(t *testing.T, source string, keys map[string]string) graph.ContractBoundaryReceipt {
	t.Helper()
	receipt := &contractBoundaryReceipt{Version: contractBoundaryReceiptVersion, FilePath: "fixture/routes.go", Source: contractInputHash([]byte(source)), Policy: "current-policy", ProducedInputs: keys}
	row, err := contractCoreStoredReceipt("fixture", "", contractCoreInputChange{FilePath: receipt.FilePath, Current: receipt, SourceFingerprint: receipt.Source})
	require.NoError(t, err)
	return row
}
