package indexer

import (
	"os"
	"testing"

	"github.com/zzet/gortex/internal/parser/crashpool"
)

// crashWorkerEnv makes the indexer test binary re-execute itself as a
// crashpool worker subprocess instead of running the test suite.
const crashWorkerEnv = "GORTEX_INDEXER_TEST_PARSEWORKER"

// TestMain lets crash-isolation tests use the test binary itself as the
// parser worker subprocess — no built gortex binary required.
func TestMain(m *testing.M) {
	if code, handled := runGoListHoldHelper(); handled {
		os.Exit(code)
	}
	if os.Getenv(crashWorkerEnv) == "1" {
		_ = crashpool.RunWorker(os.Stdin, os.Stdout)
		os.Exit(0)
	}
	os.Exit(m.Run())
}
