package indexer

import "testing"

func TestOneShotShadowBudgetFor(t *testing.T) {
	const gib = int64(1) << 30
	for _, tc := range []struct {
		physical uint64
		want     int64
	}{
		{0, defaultShadowProcessBudgetBytes},       // unknown host: daemon default
		{2 << 30, defaultShadowProcessBudgetBytes}, // a quarter is below the floor
		{16 << 30, 4 * gib},                        // a quarter of RAM
		{128 << 30, 32 * gib},                      // the reporter's 128 GB host
	} {
		if got := oneShotShadowBudgetFor(tc.physical); got != tc.want {
			t.Errorf("oneShotShadowBudgetFor(%d) = %d, want %d", tc.physical, got, tc.want)
		}
	}
	if got := oneShotShadowBudgetFor(^uint64(0)); got <= 0 {
		t.Fatalf("oneShotShadowBudgetFor(max) = %d: the budget wrapped", got)
	}

	// A 9,000-file repository is refused by the daemon default but admitted by
	// the one-shot budget of a 16 GB host.
	weight := shadowAdmissionWeight(9000, 40<<20)
	if weight <= defaultShadowProcessBudgetBytes {
		t.Fatalf("9,000 files weigh %d, not past the daemon budget", weight)
	}
	if weight > oneShotShadowBudgetFor(16<<30) {
		t.Fatalf("9,000 files weigh %d, past the one-shot budget of a 16 GB host", weight)
	}
}
