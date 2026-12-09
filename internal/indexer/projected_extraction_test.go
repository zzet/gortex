package indexer

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// countingParseExtractor counts the parses of one language's real extractor.
type countingParseExtractor struct {
	inner parser.Extractor
	calls atomic.Int32
}

func (e *countingParseExtractor) Language() string     { return e.inner.Language() }
func (e *countingParseExtractor) Extensions() []string { return e.inner.Extensions() }
func (e *countingParseExtractor) Extract(path string, src []byte) (*parser.ExtractionResult, error) {
	e.calls.Add(1)
	return e.inner.Extract(path, src)
}

func (e *countingParseExtractor) ExtractWithOptions(path string, src []byte, opts parser.ExtractionOptions) (*parser.ExtractionResult, error) {
	e.calls.Add(1)
	return parser.Extract(e.inner, path, src, opts)
}

const handoffBefore = `package handoff

// TODO: tighten the limit.
const Limit = 3

type Greeter struct{ Name string }

func (g *Greeter) Greet(other string) string { return g.Name + other }

func helper(n int) int { return n + Limit }
`

// handoffAfter shifts every declaration down and adds one, so the patch
// rewrites every row of the file.
const handoffAfter = `package handoff

import "strings"

// TODO: tighten the limit.
const Limit = 3

type Greeter struct{ Name string }

func (g *Greeter) Greet(other string) string { return g.Name + strings.ToUpper(other) }

func helper(n int) int { return n + Limit }

func Added() int { return helper(1) }
`

// newHandoffFixture indexes a one-file Go repository with a counting Go
// extractor and returns the indexer, its graph, the file and the counter.
func newHandoffFixture(t *testing.T) (*Indexer, graph.Store, string, *countingParseExtractor) {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/handoff\n\ngo 1.22\n"), 0o644))
	abs := filepath.Join(dir, "handoff.go")
	require.NoError(t, os.WriteFile(abs, []byte(handoffBefore), 0o644))
	g := graph.New()
	idx := newProjectionTestIndexer(t, g, config.Default().Index)
	inner, ok := idx.registry.GetByLanguage("go")
	require.True(t, ok)
	counter := &countingParseExtractor{inner: inner}
	idx.registry.Register(counter)
	idx.SetRepoPrefix("handoff")
	_, err := idx.Index(dir)
	require.NoError(t, err)
	return idx, g, abs, counter
}

// writeAndPatch writes src to abs and runs the graph patch a write triggers.
func writeAndPatch(t *testing.T, idx *Indexer, abs string, src string) {
	t.Helper()
	require.NoError(t, os.WriteFile(abs, []byte(src), 0o644))
	result, err := idx.IncrementalReindexPaths(idx.RootPath(), []string{abs})
	require.NoError(t, err)
	require.Empty(t, result.FailedFiles)
}

// fileGraph renders the file's nodes and outgoing edges, metadata included,
// in a stable order.
func fileGraph(g graph.Store, graphPath string) []string {
	var rows []string
	for _, n := range g.GetFileNodes(graphPath) {
		rows = append(rows, fmt.Sprintf("node %s %s %d-%d %v", n.ID, n.Kind, n.StartLine, n.EndLine, n.Meta))
		for _, e := range g.GetOutEdges(n.ID) {
			rows = append(rows, fmt.Sprintf("edge %s %s %s %d %v", e.From, e.Kind, e.To, e.Line, e.Meta))
		}
	}
	sort.Strings(rows)
	return rows
}

func projectedHandoffs(idx *Indexer) int {
	idx.projectedMu.Lock()
	defer idx.projectedMu.Unlock()
	return len(idx.projected)
}

// A write projects its bytes before writing them; the patch that follows
// takes that extraction instead of parsing the file again, and stores the
// same graph as a patch that parses for itself.
func TestWritePatchReusesProjectionExtraction(t *testing.T) {
	handoffIdx, handoffGraph, handoffAbs, handoffParses := newHandoffFixture(t)
	parseIdx, parseGraph, parseAbs, parseParses := newHandoffFixture(t)

	handoffParses.calls.Store(0)
	_, err := handoffIdx.ProjectWrite(t.Context(), handoffAbs, []byte(handoffAfter))
	require.NoError(t, err)
	require.Equal(t, 1, projectedHandoffs(handoffIdx))
	writeAndPatch(t, handoffIdx, handoffAbs, handoffAfter)
	require.EqualValues(t, 1, handoffParses.calls.Load(), "the patch parsed the projected bytes again")
	require.Zero(t, projectedHandoffs(handoffIdx))

	// The read projection hands nothing off, so this patch parses.
	parseParses.calls.Store(0)
	_, err = parseIdx.ProjectSource(t.Context(), parseAbs, []byte(handoffAfter))
	require.NoError(t, err)
	require.Zero(t, projectedHandoffs(parseIdx))
	writeAndPatch(t, parseIdx, parseAbs, handoffAfter)
	require.EqualValues(t, 2, parseParses.calls.Load())

	want := fileGraph(parseGraph, "handoff/handoff.go")
	require.NotEmpty(t, want)
	require.Contains(t, fmt.Sprint(want), "handoff/handoff.go::Added")
	require.Equal(t, want, fileGraph(handoffGraph, "handoff/handoff.go"))
}

// When the file holds other bytes than the projection saw, such as a newer
// write that landed in between, the patch parses what is on disk and drops
// the handoff.
func TestWritePatchParsesWhenBytesDifferFromProjection(t *testing.T) {
	idx, g, abs, parses := newHandoffFixture(t)

	parses.calls.Store(0)
	_, err := idx.ProjectWrite(t.Context(), abs, []byte(handoffBefore+"\nfunc Stale() {}\n"))
	require.NoError(t, err)
	writeAndPatch(t, idx, abs, handoffAfter)
	require.EqualValues(t, 2, parses.calls.Load(), "the patch must parse bytes it was not handed")
	require.Zero(t, projectedHandoffs(idx))

	rows := fmt.Sprint(fileGraph(g, "handoff/handoff.go"))
	require.Contains(t, rows, "handoff/handoff.go::Added")
	require.NotContains(t, rows, "handoff/handoff.go::Stale")
}

// A handoff nobody takes, as for a refused write, is bounded and freed.
func TestProjectedHandoffsAreBoundedAndReleased(t *testing.T) {
	idx, _, abs, _ := newHandoffFixture(t)
	dir := filepath.Dir(abs)
	for i := range projectedHandoffMaxFiles + 2 {
		_, err := idx.ProjectWrite(t.Context(), filepath.Join(dir, fmt.Sprintf("f%d.go", i)), []byte(handoffAfter))
		require.NoError(t, err)
	}
	require.Equal(t, projectedHandoffMaxFiles, projectedHandoffs(idx))
	idx.projectedMu.Lock()
	oldest := idx.projectedOrder[0]
	idx.projectedMu.Unlock()
	require.Equal(t, filepath.Join(dir, "f2.go"), oldest.absPath)

	// Expiry frees the tree without waiting for a patch.
	idx.expireProjectedExtraction(oldest)
	require.Equal(t, projectedHandoffMaxFiles-1, projectedHandoffs(idx))
	require.Nil(t, oldest.result.Tree)

	idx.releaseProjectedExtractions()
	require.Zero(t, projectedHandoffs(idx))
}
