package mcp

import "testing"

func simulationSignatureServer(t *testing.T, params, args string) *Server {
	t.Helper()
	s, _ := setupMoveInlineRepo(t, map[string]string{
		"target.go":      "package p\n\nfunc Target(" + params + ") {}\n",
		"caller.go":      "package p\n\nfunc Caller() { Target(" + args + ") }\n",
		"caller_test.go": "package p\n\nimport \"testing\"\n\nfunc TestCaller(t *testing.T) { Caller() }\n",
	})
	s.indexer.ResolveAll()
	return s
}
