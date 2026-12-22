package testenv

import (
	"os"
	"strconv"
	"testing"
)

// DeepEnv selects the full-scale workload of the tests that scale one. CI
// sets it on deep runs (nightly, manual, and pull requests labelled
// ci:full); every other run, local runs included, gets the reduced scale.
const DeepEnv = "GORTEX_TEST_DEEP"

// Deep reports whether this run asked for full-scale test workloads. A heavy
// test keeps a reduced workload by default, one that still checks its
// invariant, and runs its whole sweep, seed corpus or fixture scale only when
// Deep is true. Scale the workload, never the assertions.
//
// An unset or empty value is off. Any other value must parse as a bool, so a
// typo fails the test instead of silently running the reduced scale.
func Deep(tb testing.TB) bool {
	tb.Helper()
	raw := os.Getenv(DeepEnv)
	if raw == "" {
		return false
	}
	on, err := strconv.ParseBool(raw)
	if err != nil {
		tb.Fatalf("%s=%q is not a bool", DeepEnv, raw)
	}
	return on
}
