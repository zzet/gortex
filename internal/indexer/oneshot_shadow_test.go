//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"math"
	"testing"
)

func TestOneShotShadowBudgetFor(t *testing.T) {
	const gib = int64(1) << 30
	const noRuntimeLimit = int64(math.MaxInt64)
	for _, tc := range []struct {
		name     string
		physical uint64
		cgroup   uint64
		runtime  int64
		want     int64
	}{
		{"unknown host", 0, 0, noRuntimeLimit, defaultShadowProcessBudgetBytes},
		{"small host hits the floor", 2 << 30, 0, noRuntimeLimit, defaultShadowProcessBudgetBytes},
		{"a quarter of RAM", 16 << 30, 0, noRuntimeLimit, 4 * gib},
		{"128 GB host", 128 << 30, 0, noRuntimeLimit, 32 * gib},
		{"cgroup limit below RAM", 128 << 30, 8 << 30, noRuntimeLimit, 2 * gib},
		{"4 GiB container hits the floor", 128 << 30, 4 << 30, noRuntimeLimit, defaultShadowProcessBudgetBytes},
		{"implausible cgroup value ignored", 16 << 30, 1 << 62, noRuntimeLimit, 4 * gib},
		{"GOMEMLIMIT below RAM", 128 << 30, 0, 12 << 30, 3 * gib},
		{"smallest of the three", 128 << 30, 16 << 30, 8 << 30, 2 * gib},
		{"runtime limit on an unknown host", 0, 0, 20 << 30, 5 * gib},
	} {
		if got := oneShotShadowBudgetFor(tc.physical, tc.cgroup, tc.runtime); got != tc.want {
			t.Errorf("%s: oneShotShadowBudgetFor = %d, want %d", tc.name, got, tc.want)
		}
	}
	if got := oneShotShadowBudgetFor(^uint64(0), 0, noRuntimeLimit); got <= 0 {
		t.Fatalf("oneShotShadowBudgetFor(max) = %d: the budget wrapped", got)
	}

	// A 9,000-file repository is refused by the daemon default but admitted by
	// the one-shot budget of a 16 GB host.
	weight := shadowAdmissionWeight(9000, 40<<20)
	if weight <= defaultShadowProcessBudgetBytes {
		t.Fatalf("9,000 files weigh %d, not past the daemon budget", weight)
	}
	if weight > oneShotShadowBudgetFor(16<<30, 0, noRuntimeLimit) {
		t.Fatalf("9,000 files weigh %d, past the one-shot budget of a 16 GB host", weight)
	}
}
