package mcp

import "github.com/zzet/gortex/internal/graph"

// Any symbol join would consult the stale selected/base graph and incorrectly
// imply that it describes the currently pending checkout. Other reader calls
// also fail because the embedded interface deliberately has no implementation.
type pendingDetectReader struct {
	graph.Reader
	reads int
}

func (r *pendingDetectReader) GetFileNodes(string) []*graph.Node {
	r.reads++
	panic("pending checkout detection must not read graph symbols")
}
