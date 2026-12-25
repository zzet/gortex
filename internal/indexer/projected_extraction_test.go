//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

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

// handoffCount counts the handoffs idx owns in the process-wide set.
func handoffCount(idx *Indexer) int {
	projectedHandoffs.mu.Lock()
	defer projectedHandoffs.mu.Unlock()
	n := 0
	for _, entry := range projectedHandoffs.order {
		if entry.owner == idx {
			n++
		}
	}
	return n
}

// metaSnapshot renders every node's and edge's metadata.
func metaSnapshot(p *Projection) string {
	var b strings.Builder
	for _, n := range p.Nodes {
		fmt.Fprintf(&b, "%s %v\n", n.ID, n.Meta)
	}
	for _, e := range p.Edges {
		fmt.Fprintf(&b, "%s>%s %v\n", e.From, e.To, e.Meta)
	}
	return b.String()
}

// A write projects its bytes before writing them; the patch that follows
// takes that extraction instead of parsing the file again, and stores the
// same graph as a patch that parses for itself.
func TestWritePatchReusesProjectionExtraction(t *testing.T) {
	handoffIdx, handoffGraph, handoffAbs, handoffParses := newHandoffFixture(t)
	parseIdx, parseGraph, parseAbs, parseParses := newHandoffFixture(t)

	handoffParses.calls.Store(0)
	projection, err := handoffIdx.ProjectWrite(t.Context(), handoffAbs, []byte(handoffAfter))
	require.NoError(t, err)
	require.Equal(t, 1, handoffCount(handoffIdx))
	published := metaSnapshot(projection)
	writeAndPatch(t, handoffIdx, handoffAbs, handoffAfter)
	require.EqualValues(t, 1, handoffParses.calls.Load(), "the patch parsed the projected bytes again")
	require.Zero(t, handoffCount(handoffIdx))
	// The patch stamped fingerprints and contract inputs onto the handed-off
	// nodes; the projection readers see must not have changed with them.
	require.Equal(t, published, metaSnapshot(projection))

	// The read projection hands nothing off, so this patch parses.
	parseParses.calls.Store(0)
	_, err = parseIdx.ProjectSource(t.Context(), parseAbs, []byte(handoffAfter))
	require.NoError(t, err)
	require.Zero(t, handoffCount(parseIdx))
	writeAndPatch(t, parseIdx, parseAbs, handoffAfter)
	require.EqualValues(t, 2, parseParses.calls.Load())

	want := fileGraph(parseGraph, "handoff/handoff.go")
	require.NotEmpty(t, want)
	require.Contains(t, fmt.Sprint(want), "handoff/handoff.go::Added")
	require.Equal(t, want, fileGraph(handoffGraph, "handoff/handoff.go"))
}

// heldGoExtractor parses only after release is closed.
type heldGoExtractor struct {
	parser.Extractor
	release chan struct{}
}

func (e heldGoExtractor) Extract(path string, src []byte) (*parser.ExtractionResult, error) {
	<-e.release
	return e.Extractor.Extract(path, src)
}

// A write whose parse outlives the deadline can still have its projection, even
// if its request has ended by then. The patch parses for itself: the late
// extraction could push out that of a newer write.
func TestProjectWriteLateDeliversAfterTheDeadline(t *testing.T) {
	dir := t.TempDir()
	path, src := filepath.Join(dir, "f.go"), []byte("package p\n\nfunc F() { G() }\n\nfunc G() {}\n")
	idx := newProjectionTestIndexer(t, graph.New(), config.Default().Index)
	idx.SetRootPath(dir)
	want, err := idx.ProjectSource(t.Context(), path, src)
	require.NoError(t, err)

	inner, ok := idx.registry.GetByLanguage("go")
	require.True(t, ok)
	held := heldGoExtractor{Extractor: inner, release: make(chan struct{})}
	idx.registry.Register(held)
	ctx, cancel := context.WithCancel(t.Context())
	projection, late, err := idx.ProjectWriteLate(ctx, path, src)
	cancel()
	require.ErrorIs(t, err, ErrProjectionDeadline)
	require.Nil(t, projection)
	close(held.release)
	got := <-late
	require.NotNil(t, got)
	require.Equal(t, want.ContentHash, got.ContentHash)
	require.Empty(t, DiffProjectedNodes(got.Nodes, want.Nodes))
	require.Len(t, got.Edges, len(want.Edges))
	_, open := <-late
	require.False(t, open)
	require.Zero(t, handoffCount(idx))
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
	require.Zero(t, handoffCount(idx))

	rows := fmt.Sprint(fileGraph(g, "handoff/handoff.go"))
	require.Contains(t, rows, "handoff/handoff.go::Added")
	require.NotContains(t, rows, "handoff/handoff.go::Stale")
}

// A handoff nobody takes, as for a refused write, is bounded and freed, and
// a large source is not handed off at all.
func TestProjectedHandoffsAreBoundedAndReleased(t *testing.T) {
	idx, _, abs, _ := newHandoffFixture(t)
	dir := filepath.Dir(abs)
	for i := range projectedHandoffMaxFiles + 2 {
		_, err := idx.ProjectWrite(t.Context(), filepath.Join(dir, fmt.Sprintf("f%d.go", i)), []byte(handoffAfter))
		require.NoError(t, err)
	}
	require.Equal(t, projectedHandoffMaxFiles, handoffCount(idx))
	projectedHandoffs.mu.Lock()
	oldest := projectedHandoffs.order[0]
	projectedHandoffs.mu.Unlock()
	require.Equal(t, filepath.Join(dir, "f2.go"), oldest.absPath)

	// Expiry frees the tree without waiting for a patch.
	projectedHandoffs.expire(oldest)
	require.Equal(t, projectedHandoffMaxFiles-1, handoffCount(idx))
	require.Nil(t, oldest.result.Tree)

	// A source over the bound keeps the double parse and evicts nothing.
	ext, _ := idx.registry.GetByLanguage("go")
	big := make([]byte, projectedHandoffMaxBytes+1)
	result := &parser.ExtractionResult{}
	require.Same(t, result, idx.offerProjectedExtraction(filepath.Join(dir, "big.go"), "big.go", "go", ext, nil, false, big, result))
	require.Equal(t, projectedHandoffMaxFiles-1, handoffCount(idx))

	idx.releaseProjectedExtractions()
	require.Zero(t, handoffCount(idx))
}

// The projection's extraction queued the silent-zero note before the write;
// a pass may flush the queue before the patch takes the extraction, so the
// take queues it again for the patch's own pass.
func TestTakenSilentZeroExtractionRequeuesItsNote(t *testing.T) {
	idx, _, abs, _ := newHandoffFixture(t)
	ext, _ := idx.registry.GetByLanguage("go")
	src := []byte("package handoff\n\nfunc broken( {\n")
	silent := &parser.ExtractionResult{Nodes: []*graph.Node{{
		ID: "handoff.go", Kind: graph.KindFile, FilePath: "handoff.go",
		Meta: map[string]any{"parse_health": "partial"},
	}}}
	require.True(t, silentZeroExtraction(silent))
	idx.offerProjectedExtraction(abs, "handoff.go", "go", ext, idx.extractionOptions.Load(), idx.crashIsolationEnabled(), src, silent)

	idx.silentZeroMu.Lock()
	clear(idx.silentZero)
	idx.silentZeroMu.Unlock()
	require.NotNil(t, idx.takeProjectedExtraction(abs, "handoff.go", "go", ext, idx.crashIsolationEnabled(), src))
	idx.silentZeroMu.Lock()
	_, queued := idx.silentZero["handoff.go"]
	idx.silentZeroMu.Unlock()
	require.True(t, queued)
}

// The handoff set is shared by every Indexer in the process. An indexer
// takes and releases only the handoffs it projected.
func TestProjectedHandoffsBelongToTheirIndexer(t *testing.T) {
	a, _, abs, _ := newHandoffFixture(t)
	b, _, otherAbs, _ := newHandoffFixture(t)
	// One registry for both, so only the owner check can tell them apart.
	b.registry = a.registry
	ext, _ := a.registry.GetByLanguage("go")
	src := []byte(handoffAfter)

	// Same path: B does not take A's handoff and leaves it in place.
	_, err := a.ProjectWrite(t.Context(), abs, src)
	require.NoError(t, err)
	require.Nil(t, b.takeProjectedExtraction(abs, "handoff.go", "go", ext, b.crashIsolationEnabled(), src))
	require.Equal(t, 1, handoffCount(a))

	// Closing A frees only A's handoffs.
	_, err = b.ProjectWrite(t.Context(), otherAbs, src)
	require.NoError(t, err)
	a.releaseProjectedExtractions()
	require.Zero(t, handoffCount(a))
	require.Equal(t, 1, handoffCount(b))
	taken := b.takeProjectedExtraction(otherAbs, "handoff.go", "go", ext, b.crashIsolationEnabled(), src)
	require.NotNil(t, taken)
	require.NotNil(t, taken.Tree, "B's handoff must keep its tree when A closes")
	taken.ReleaseTree()
}
