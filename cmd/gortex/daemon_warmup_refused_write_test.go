package main

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/resolver"
)

// refusal picks the batches of rebound references a store refuses, by where their
// references go or by their number. Batches count from the first scan for
// unresolved references.
type refusal func(batch int64, targets []string) bool

func refuseNone(int64, []string) bool { return false }

func refuseAll(int64, []string) bool { return true }

func refuseBatch(n int64) refusal { return func(batch int64, _ []string) bool { return batch == n } }

// refuseFirst refuses the first batch with a matching target.
func refuseFirst(match func(target string) bool) refusal {
	var refused atomic.Bool
	return func(_ int64, targets []string) bool {
		return slices.ContainsFunc(targets, match) && refused.CompareAndSwap(false, true)
	}
}

// toParameter matches what the dataflow step writes: it leads an argument on from
// the called function to the parameter.
func toParameter(target string) bool { return strings.Contains(target, "#param:") }

// toOutsideCall matches the derived links for calls into other modules.
func toOutsideCall(target string) bool { return strings.HasPrefix(target, "external-call::") }

// refusingWriteStore refuses batches of rebound references, as the store does
// when its writer stays busy for longer than a rebind waits.
type refusingWriteStore struct {
	*store_sqlite.Store
	refuse  atomic.Value // refusal
	scanned atomic.Bool
	batches atomic.Int64
	refused atomic.Int64
}

func (s *refusingWriteStore) BeginUnresolvedEdgeScan(ctx context.Context) (graph.UnresolvedEdgeScan, error) {
	s.scanned.Store(true)
	return s.Store.BeginUnresolvedEdgeScan(ctx)
}

func (s *refusingWriteStore) refuses(targets []string) bool {
	return len(targets) > 0 && s.scanned.Load() && s.refuse.Load().(refusal)(s.batches.Add(1), targets)
}

func (s *refusingWriteStore) RefusedRebinds() int64 { return s.refused.Load() }

func (s *refusingWriteStore) ReindexEdges(batch []graph.EdgeReindex) { s.ReindexEdgesApplied(batch) }

func (s *refusingWriteStore) ReindexEdgesApplied(batch []graph.EdgeReindex) bool {
	if !s.ReindexEdgesTryApplied(batch, 0) {
		s.refused.Add(1)
		return false
	}
	return true
}

func (s *refusingWriteStore) ReindexEdgesTryApplied(batch []graph.EdgeReindex, maxWait time.Duration) bool {
	targets := make([]string, len(batch))
	for i := range batch {
		targets[i] = batch[i].Edge.To
	}
	return !s.refuses(targets) && s.Store.ReindexEdgesTryApplied(batch, maxWait)
}

func (s *refusingWriteStore) ReindexUnresolvedEdgeTargets(batch []graph.UnresolvedEdgeTargetReindex) {
	s.ReindexUnresolvedEdgeTargetsApplied(batch)
}

func (s *refusingWriteStore) ReindexUnresolvedEdgeTargetsApplied(batch []graph.UnresolvedEdgeTargetReindex) bool {
	targets := make([]string, len(batch))
	for i := range batch {
		targets[i] = batch[i].NewTo
	}
	if s.refuses(targets) {
		s.refused.Add(1)
		return false
	}
	return s.Store.ReindexUnresolvedEdgeTargetsApplied(batch)
}

// coldStart is one daemon start over a repository its store does not know yet.
type coldStart struct {
	store  *refusingWriteStore
	state  *daemonState
	warmup *warmupTimings
	logger *zap.Logger
	logs   *observer.ObservedLogs
	// batches is how many batches the start wrote, readyBatches how many of
	// them before its references became queryable.
	batches, readyBatches int64
}

func runColdStart(t *testing.T, repo string, refuse refusal) *coldStart {
	t.Helper()
	dir := t.TempDir()
	backend, err := store_sqlite.Open(filepath.Join(dir, "store.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, backend.Close()) })
	store := &refusingWriteStore{Store: backend}
	store.refuse.Store(refuse)
	cm, err := config.NewConfigManager(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	require.NoError(t, cm.Global().AddRepo(config.RepoEntry{Path: repo}))
	core, logs := observer.New(zap.InfoLevel)
	logger := zap.New(core)
	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	idx := indexer.New(store, reg, config.Default().Index, logger)
	mi := indexer.NewMultiIndexer(store, reg, idx.Search(), cm, logger)
	t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })

	start := &coldStart{store: store, logger: logger, logs: logs}
	start.state = &daemonState{graph: store, indexer: idx, multiIndexer: mi, configManager: cm}
	mw, warmup := warmupDaemonState(start.state, logger, func() {
		if start.readyBatches == 0 {
			start.readyBatches = store.batches.Load()
		}
	})
	if mw != nil {
		require.NoError(t, mw.Stop())
	}
	require.NotNil(t, warmup)
	start.warmup, start.batches = warmup, store.batches.Load()
	return start
}

// graph has one sorted line per node and link, with everything the store keeps
// about it. Only the evidence is left out for an argument that is itself the
// result of a call: a first pass binds its link while the called function is
// still open, and a repeated pass, which knows the function, records stronger
// evidence for the same link.
func (s *coldStart) graph() []string {
	var lines []string
	called := map[string]bool{}
	for _, n := range s.store.AllNodes() {
		lines = append(lines, fmt.Sprintf("node %+v", *n))
		called[n.ID] = n.Kind == graph.KindFunction || n.Kind == graph.KindMethod
	}
	for _, e := range s.store.AllEdges() {
		link := *e
		if link.Kind == graph.EdgeArgOf && called[link.From] {
			link.Origin, link.Confidence, link.Meta = "", 0, maps.Clone(link.Meta)
			delete(link.Meta, "go_selector")
		}
		lines = append(lines, fmt.Sprintf("link %+v", link))
	}
	slices.Sort(lines)
	return lines
}

// onlyIn returns the lines of a that b does not have. Both are sorted.
func onlyIn(a, b []string) []string {
	return slices.DeleteFunc(slices.Clone(a), func(line string) bool {
		_, found := slices.BinarySearch(b, line)
		return found
	})
}

// writeShelfRepository writes a small Go module whose packages build on each
// other, with everything the later startup steps derive links from: interfaces
// and their implementations, an override through an embedded type, field reads
// and writes, an environment variable, a started process, tests, and a call into
// a module from outside.
func writeShelfRepository(t *testing.T) string {
	t.Helper()
	const shelf = `package shelfN

import (
	"errors"
	"os"
	"os/exec"
PREVIMPORT)

type Item struct {
	Name  string
	Price int
}

type Repo interface {
	Load(id string) (Item, error)
	Save(item Item) error
}

type base struct{ path string }

func (b *base) Path() string { return b.path }

func (b *base) Save(item Item) error { return check(item) }

func check(item Item) error {
	if item.Name == "" {
		return errors.New("no name")
	}
	return nil
}

type Disk struct {
	base
	items map[string]Item
	loads int
}

func NewDisk() *Disk {
	d := &Disk{items: map[string]Item{}}
	d.path = os.Getenv("SHELF_N_PATH")
	return d
}

func (d *Disk) Load(id string) (Item, error) {
	d.loads++
	item := d.items[id]
	return item, check(item)
}

func (d *Disk) Save(item Item) error {
	d.items[item.Name] = item
	return d.sync()
}

func (d *Disk) sync() error { return exec.Command("sync", d.Path()).Run() }

type Cart struct {
	repo  Repo
	total int
}

func NewCart(repo Repo) *Cart { return &Cart{repo: repo} }

func (c *Cart) Add(id string) error {
	item, err := c.repo.Load(id)
	if err != nil {
		return err
	}
	c.total += item.Price
	return c.repo.Save(item)
}

func (c *Cart) Total() int { return c.totalPREVCALL }

func (c *Cart) totalWith(extra int) int { return c.total + extra }

func Fill(c *Cart, ids []string) error {
	for _, id := range ids {
		if err := c.Add(id); err != nil {
			return err
		}
	}
	return nil
}
`
	const shelfTest = `package shelfN

import "testing"

func TestFill(t *testing.T) {
	cart := NewCart(NewDisk())
	if err := Fill(cart, []string{"a"}); err == nil {
		t.Fatal("filled from an empty disk")
	}
	if cart.Total() != 0 {
		t.Fatal(cart.total)
	}
}
`
	repo := filepath.Join(t.TempDir(), "shop")
	write := func(name, body string) {
		path := filepath.Join(repo, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
	}
	write("go.mod", "module example.com/shop\n\ngo 1.22\n\nrequire example.org/label v1.0.0\n")
	var imports, calls strings.Builder
	for n := range 4 {
		prevImport, prevCall := "", ""
		if n > 0 {
			prevImport = fmt.Sprintf("\n\t\"example.com/shop/shelf%d\"\n", n-1)
			prevCall = fmt.Sprintf("With(shelf%d.NewCart(shelf%d.NewDisk()).Total())", n-1, n-1)
		}
		fill := strings.NewReplacer("PREVIMPORT", prevImport, "PREVCALL", prevCall, "shelfN", fmt.Sprintf("shelf%d", n), "SHELF_N", fmt.Sprintf("SHELF_%d", n))
		write(fmt.Sprintf("shelf%d/shelf.go", n), fill.Replace(shelf))
		write(fmt.Sprintf("shelf%d/shelf_test.go", n), fill.Replace(shelfTest))
		fmt.Fprintf(&imports, "\t\"example.com/shop/shelf%d\"\n", n)
		fmt.Fprintf(&calls, "\t_ = shelf%d.Fill(shelf%d.NewCart(shelf%d.NewDisk()), nil)\n", n, n, n)
	}
	write("main.go", "package main\n\nimport (\n"+imports.String()+"\n\t\"example.org/label\"\n)\n\nfunc main() {\n"+calls.String()+"\tlabel.Print()\n}\n")
	return repo
}

// A refused write must not show in the graph a startup ends with: the warmup
// repeats the refused pass before any later step reads its links. That includes
// the dataflow step, which does not report a refused write itself.
func TestRefusedStartupWriteLeavesTheSameGraph(t *testing.T) {
	t.Setenv("GORTEX_PARSER_ISOLATION", "0")
	t.Setenv("GORTEX_RESOLVE_CHUNK_SIZE", "16")
	repo := writeShelfRepository(t)
	normal := runColdStart(t, repo, refuseNone)
	require.NoError(t, normal.warmup.resolveErr)
	require.Greater(t, normal.readyBatches, int64(4), "the refused batch needs written ones before it and unwritten ones after it")
	require.Greater(t, normal.batches, normal.readyBatches, "the pass must still write after its references became queryable")
	want := normal.graph()
	kinds := map[graph.EdgeKind]bool{}
	for _, e := range normal.store.AllEdges() {
		kinds[e.Kind] = true
	}
	for _, kind := range []graph.EdgeKind{graph.EdgeImplements, graph.EdgeOverrides, graph.EdgeTests, graph.EdgeAccessesField, graph.EdgeReadsEnv, graph.EdgeExecutesProcess} {
		require.True(t, kinds[kind], "the repository must give the later steps %s links to derive", kind)
	}

	for name, refuse := range map[string]refusal{
		"first":             refuseBatch(1),
		"middle":            refuseBatch(normal.readyBatches / 2),
		"last before ready": refuseBatch(normal.readyBatches),
		"first after ready": refuseBatch(normal.readyBatches + 1),
		"dataflow":          refuseFirst(toParameter),
	} {
		t.Run(name, func(t *testing.T) {
			start := runColdStart(t, repo, refuse)
			require.Len(t, start.logs.FilterMessage("daemon: the store refused a write of a startup resolve pass; repeating the pass").All(), 1)
			assert.NoError(t, start.warmup.resolveErr)
			got := start.graph()
			assert.Empty(t, onlyIn(want, got), "missing after the refused write")
			assert.Empty(t, onlyIn(got, want), "added by the refused write")
		})
	}
}

// A startup whose repeat is refused as well ends incomplete. It stays that way
// until a later retry has bound the references and derived their links, and the
// store has kept every one of these writes. Then its graph is the one of a
// startup without a refusal.
func TestIncompleteStartupWaitsForTheDerivedLinks(t *testing.T) {
	t.Setenv("GORTEX_PARSER_ISOLATION", "0")
	t.Setenv("GORTEX_RESOLVE_CHUNK_SIZE", "16")
	repo := writeShelfRepository(t)
	want := runColdStart(t, repo, refuseNone).graph()

	start := runColdStart(t, repo, refuseAll)
	require.ErrorIs(t, start.warmup.resolveErr, resolver.ErrReindexWriteRefused)
	controller := &realController{graph: start.store}
	publishWarmupCompletion(t.Context(), start.state, controller, start.logger, indexer.NewViewBuildGate(), start.warmup, time.Millisecond, time.Second)
	requireComplete := func(complete bool, when string) {
		t.Helper()
		_, owed := graph.FindRepoWork(start.store.RepoWork(""), graph.RepoWorkGlobalPasses)
		require.Equal(t, complete, controller.IsEnriched(), when)
		require.Equal(t, complete, !controller.WarmupIncomplete(), when)
		require.Equal(t, complete, !start.state.multiIndexer.RelationsPending(), when)
		require.Equal(t, complete, !owed, when)
	}
	requireComplete(false, "after the startup")

	retry := func(refuse refusal) {
		start.store.refuse.Store(refuse)
		retryWarmupCatchup(t.Context(), start.state, controller, start.logger, start.warmup, time.Now(), []time.Duration{0})
	}
	retry(func(_ int64, targets []string) bool { return slices.ContainsFunc(targets, toOutsideCall) })
	requireComplete(false, "after a retry that lost a derived link")
	retry(refuseNone)
	requireComplete(true, "after a retry without a refusal")
	got := start.graph()
	assert.Empty(t, onlyIn(want, got), "missing after the retry")
	assert.Empty(t, onlyIn(got, want), "added by the retry")
}
