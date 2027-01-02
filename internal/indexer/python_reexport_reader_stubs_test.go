package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// A reader of a changed re-export read again with its own bytes takes back the
// builtin or library target a call had (`argv.index(...)`), which reuse does
// not carry: the resolver would decide it again with the reader's imports
// bound and could leave it open. A call on a line that spells a parked or
// woken name, or one of two calls of a name on a line, is resolved as before.
func TestUnchangedReaderKeepsItsStubTargets(t *testing.T) {
	const fn = "mm.py::parse"
	const builtin = "builtin::py::list/str::index"
	prior := func(line int, to string) *graph.Edge {
		return &graph.Edge{From: fn, To: to, Kind: graph.EdgeCalls, FilePath: "mm.py", Line: line, Origin: graph.OriginTextMatched, Confidence: 0.5}
	}
	fresh := func(line int) *graph.Edge {
		return &graph.Edge{From: fn, To: "unresolved::*.index", Kind: graph.EdgeCalls, FilePath: "mm.py", Line: line}
	}
	stage := &incrementalBatchStage{
		priorNodes: []*graph.Node{{ID: fn, Kind: graph.KindFunction, Name: "parse", FilePath: "mm.py"}},
		result: &parser.ExtractionResult{Edges: []*graph.Edge{
			fresh(5),           // alone with its name: takes its target back
			fresh(7),           // on a line that spells a re-exported name
			fresh(9), fresh(9), // two calls of the name on one line
			fresh(11), // was open before
		}},
		pythonReexportLines: map[pythonReexportSite]struct{}{{from: fn, line: 7}: {}},
	}
	outByNode := map[string][]*graph.Edge{fn: {
		prior(5, builtin), prior(7, builtin), prior(9, builtin), prior(9, "unresolved::*.index"), prior(11, "unresolved::*.index"),
	}}
	restoreUnchangedReaderStubs(stage, outByNode)
	got := map[int][]string{}
	for _, e := range stage.result.Edges {
		got[e.Line] = append(got[e.Line], e.To)
	}
	require.Equal(t, []string{builtin}, got[5])
	require.Equal(t, graph.OriginTextMatched, stage.result.Edges[0].Origin)
	require.Equal(t, []string{"unresolved::*.index"}, got[7])
	require.Equal(t, []string{"unresolved::*.index", "unresolved::*.index"}, got[9])
	require.Equal(t, []string{"unresolved::*.index"}, got[11])
}

// A reader recorded as a carry-over by one chunk of a deferred catch-up and
// read with other bytes by a later chunk is no carry-over: the catch-up
// resolves its references again. One read again with its own bytes stays.
func TestDeferredCarryOverForgetsAFileReadWithOtherBytes(t *testing.T) {
	b := &reparsePendingEnrichmentBatch{}
	b.recordDeferredCarryOverFiles(true, []string{"app/mail.py", "app/keep.py"}, []string{"lg/__init__.py", "app/mail.py", "app/keep.py"})
	b.recordDeferredResolverEvidence(true, []string{"lg/__init__.py", "app/mail.py", "app/keep.py"}, nil, nil)
	b.recordDeferredCarryOverFiles(true, []string{"app/keep.py"}, []string{"app/mail.py", "app/keep.py"})
	require.Equal(t, []string{"app/keep.py"}, b.takeDeferredCarryOverFiles())
}
