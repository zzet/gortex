package mcp

import (
	"os"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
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

func writeGapFile(t *testing.T, path, body string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
}

type edgeReadSpy struct {
	graph.Store
	beforeIn  func(string)
	afterIn   func(string)
	beforeOut func(string)
}

func (s edgeReadSpy) GetInEdges(id string) []*graph.Edge {
	if s.beforeIn != nil {
		s.beforeIn(id)
	}
	edges := slices.Clone(s.Store.GetInEdges(id))
	if s.afterIn != nil {
		s.afterIn(id)
	}
	return edges
}

func (s edgeReadSpy) GetOutEdges(id string) []*graph.Edge {
	if s.beforeOut != nil {
		s.beforeOut(id)
	}
	return s.Store.GetOutEdges(id)
}
