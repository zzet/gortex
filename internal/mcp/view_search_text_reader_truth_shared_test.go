package mcp

import (
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// routeCommitOnly re-routes the fixture's checkout to its commit layer alone,
// which is the shape a coordinator publishes for the window in which it is
// moving the commit slot — and the shape a dedicated base with nothing over it
// is served in permanently.
func routeCommitOnly(t *testing.T, stack *viewStack) {
	t.Helper()
	routeViewCheckout(t, stack.store, stack.graphID, stack.commit, 0, store_sqlite.RouteActive)
}

// containsPathIn reports whether any path carries the prefix.
func containsPathIn(paths []string, prefix string) bool {
	for _, path := range paths {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}
