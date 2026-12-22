//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"testing"
)

func TestSharedFileOwnReceiptsReachExactRelationsAtFourEditsPerSecond(t *testing.T) {
	t.Setenv("GORTEX_SEARCH_REFUSAL_EVIDENCE", "1")
	t.Setenv("GORTEX_TEST_SHARED_RECEIPT_REFERENCE_RAW", "1")
	sharedReceiptComparison(t, 8, false)
}

// A real run of this benchmark supplies the separate bench evidence. No pooled
// percentile or successful subset can hide one receipt's latency or refusal.
func BenchmarkSharedFileOwnReceiptRelationsAtFourEditsPerSecond(b *testing.B) {
	b.Setenv("GORTEX_SEARCH_REFUSAL_EVIDENCE", "1")
	for range b.N {
		maximum := sharedReceiptComparison(b, 8, true)
		b.ReportMetric(maximum, "max-own-idle-ratio")
	}
}
