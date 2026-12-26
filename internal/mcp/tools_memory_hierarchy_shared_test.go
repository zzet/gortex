package mcp

import "testing"

func newHierarchyTestServer(t *testing.T) *Server {
	t.Helper()
	s := newMemoryTestServer(t)
	// Mount an in-memory global store. newMemoryManager with empty
	// args returns a no-disk manager — sufficient for tests.
	s.globalMemories = newMemoryManager("", "", nil)
	return s
}
