package mcp

import (
	"context"
	"testing"
)

// confineToTestRoot points the external source confinement at root for
// the duration of the test.
func confineToTestRoot(t *testing.T, root string) {
	t.Helper()
	orig := externalSourceRoots
	externalSourceRoots = func(_ context.Context) []string { return []string{root} }
	t.Cleanup(func() { externalSourceRoots = orig })
}
