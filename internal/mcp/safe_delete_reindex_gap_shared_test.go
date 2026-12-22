package mcp

import (
	"testing"
	"time"
)

// reindexGapBound ends a failing test instead of letting it hang; a passing
// test never waits on it.
const reindexGapBound = 5 * time.Second

func awaitGap(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(reindexGapBound):
		t.Fatalf("%s did not happen within %v", what, reindexGapBound)
	}
}

// releaseOnce closes release unless it already is.
func releaseOnce(release chan struct{}) {
	select {
	case <-release:
	default:
		close(release)
	}
}
