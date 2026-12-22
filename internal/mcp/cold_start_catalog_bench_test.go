//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"runtime"
	"testing"
)

// BenchmarkNewColdStartCatalog measures what the stdio proxy pays the first
// time it answers metadata with no daemon: the build time per op, and the
// heap one built catalogue keeps alive (retained-B/op), which the proxy holds
// until it exits.
func BenchmarkNewColdStartCatalog(b *testing.B) {
	policy := ToolPolicyConfig{Preset: "core", Mode: "defer", ProvenanceKnown: true}
	kept := make([]*ColdStartCatalog, 0, b.N)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		kept = append(kept, NewColdStartCatalog("", "", policy))
	}
	b.StopTimer()
	runtime.GC()
	runtime.ReadMemStats(&after)
	retained := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	b.ReportMetric(float64(retained)/float64(b.N), "retained-B/op")
	runtime.KeepAlive(kept)
}
