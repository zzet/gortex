package main

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"reflect"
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

// refusal picks the batches of rebound references a store refuses, by the
// references that get another target or by their number. Batches count from the
// first scan for unresolved references.
type refusal func(batch int64, moves []move) bool

// move is the old and the new target of a reference.
type move struct{ from, to string }

func refuseNone(int64, []move) bool { return false }

func refuseAll(int64, []move) bool { return true }

func refuseBatch(n int64) refusal { return func(batch int64, _ []move) bool { return batch == n } }

// refuseFirst refuses the first batch with a matching reference.
func refuseFirst(match func(move) bool) refusal {
	var refused atomic.Bool
	return func(_ int64, moves []move) bool {
		return slices.ContainsFunc(moves, match) && refused.CompareAndSwap(false, true)
	}
}

// toParameter matches what the dataflow step writes: it leads an argument on from
// the called function to the parameter. The resolver leads references to
// parameters as well, but from a name.
func toParameter(m move) bool {
	return strings.Contains(m.to, "#param:") && !graph.IsUnresolvedTarget(m.from)
}

// toOutsideCall matches the derived links for calls into other modules.
func toOutsideCall(m move) bool { return strings.HasPrefix(m.to, "external-call::") }

// refusingWriteStore refuses batches of rebound references, as the store does
// when its writer stays busy for longer than a rebind waits.
type refusingWriteStore struct {
	*store_sqlite.Store
	*refusals
	limited bool
}

type refusals struct {
	refuse  atomic.Value // refusal
	scanned atomic.Bool
	batches atomic.Int64
	refused atomic.Int64
	budgets []time.Duration
}

func newRefusingWriteStore(store *store_sqlite.Store, refuse refusal) *refusingWriteStore {
	s := &refusingWriteStore{Store: store, refusals: &refusals{}}
	s.refuse.Store(refuse)
	return s
}

const testRetryBudget = 100 * time.Millisecond

func (s *refusingWriteStore) WithRebindWaitBudget(budget time.Duration) graph.Store {
	s.budgets = append(s.budgets, budget)
	return &refusingWriteStore{Store: s.Store.WithRebindWaitBudget(budget).(*store_sqlite.Store), refusals: s.refusals, limited: true}
}

func (s *refusingWriteStore) BeginUnresolvedEdgeScan(ctx context.Context) (graph.UnresolvedEdgeScan, error) {
	s.scanned.Store(true)
	return s.Store.BeginUnresolvedEdgeScan(ctx)
}

func (s *refusingWriteStore) refuses(size int, moves []move) bool {
	return size > 0 && s.scanned.Load() && s.refuse.Load().(refusal)(s.batches.Add(1), moves)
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
	var moves []move
	for i := range batch {
		// A reference that only gets another source keeps its target.
		if m := (move{batch[i].OldTo, batch[i].Edge.To}); m.from != m.to {
			moves = append(moves, m)
		}
	}
	if s.refuses(len(batch), moves) {
		if !slices.ContainsFunc(moves, toOutsideCall) {
			return false
		}
		release, err := s.HoldWriteGate(context.Background())
		if err != nil {
			panic(err)
		}
		defer release()
		window := 40 * time.Millisecond
		if s.limited {
			window = time.Hour
		}
		defer s.SetBusyRetryTimeoutForTest(window)()
	}
	return s.Store.ReindexEdgesTryApplied(batch, maxWait)
}

func (s *refusingWriteStore) ReindexUnresolvedEdgeTargets(batch []graph.UnresolvedEdgeTargetReindex) {
	s.ReindexUnresolvedEdgeTargetsApplied(batch)
}

func (s *refusingWriteStore) ReindexUnresolvedEdgeTargetsApplied(batch []graph.UnresolvedEdgeTargetReindex) bool {
	moves := make([]move, len(batch))
	for i := range batch {
		moves[i] = move{batch[i].Old.To, batch[i].NewTo}
	}
	if s.refuses(len(batch), moves) {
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
	return runStart(t, t.TempDir(), repo, refuse, false)
}

func runStart(t *testing.T, dir, repo string, refuse refusal, countFromOpen bool) *coldStart {
	t.Helper()
	backend, err := store_sqlite.Open(filepath.Join(dir, "store.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, backend.Close()) })
	store := newRefusingWriteStore(backend, refuse)
	store.scanned.Store(countFromOpen)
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
	mi.SetDerivationRetryBudgetForTest(testRetryBudget)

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

// reports returns the warnings and errors about a refused write.
func (s *coldStart) reports() []string {
	var reports []string
	for _, entry := range s.logs.All() {
		report := fmt.Sprintf("%s: %v", entry.Message, entry.ContextMap()["error"])
		refused := strings.Contains(report, "the store refused a write") || strings.Contains(report, resolver.ErrReindexWriteRefused.Error())
		if refused && entry.Level >= zap.WarnLevel {
			reports = append(reports, report)
		}
	}
	return reports
}

// resolvePasses counts the runs of the whole resolve pass, derivedPasses the ones
// of the steps that derive links.
func (s *coldStart) resolvePasses() int {
	return s.logs.FilterMessage("DEFERRED-TIMING master setup").Len()
}

func (s *coldStart) derivedPasses() int {
	return s.logs.FilterMessage("global passes complete").Len()
}

// graphLines is a graph with one sorted line per node and link, with everything
// the store keeps about it. stronger has the only other line that differences
// accepts for a link: the one of strongerEvidence.
type graphLines struct {
	lines    []string
	stronger map[string]string
}

func (s *coldStart) graph() graphLines { return linesOf(s.store.AllNodes(), s.store.AllEdges()) }

func linesOf(nodes []*graph.Node, edges []*graph.Edge) graphLines {
	g := graphLines{stronger: map[string]string{}}
	called := map[string]bool{}
	for _, n := range nodes {
		g.lines = append(g.lines, fmt.Sprintf("node %+v", *n))
		called[n.ID] = n.Kind == graph.KindFunction || n.Kind == graph.KindMethod
	}
	for _, e := range edges {
		line := fmt.Sprintf("link %+v", *e)
		g.lines = append(g.lines, line)
		if e.Kind == graph.EdgeArgOf && called[e.From] {
			if proven, ok := strongerEvidence(*e); ok {
				g.stronger[line] = fmt.Sprintf("link %+v", proven)
			}
		}
	}
	slices.Sort(g.lines)
	return g
}

// strongerEvidence returns what a repeated pass records for an argument that is
// itself the result of a call. A first pass binds its link while the called
// function is still open and can only infer it. A repeated pass knows that
// function and finds the same link through the import, or through the receiver if
// both are methods of one type. It reports false if the link does not have the
// evidence of a first pass or was found in another way.
func strongerEvidence(link graph.Edge) (graph.Edge, bool) {
	if _, proven := link.Meta["go_selector"]; proven || link.Origin != graph.OriginASTInferred || link.Confidence != 0 {
		return link, false
	}
	function, _, _ := strings.Cut(link.To, "#param:")
	file, name, _ := strings.Cut(function, "::")
	method, imported := strings.Contains(name, "."), path.Dir(file) != path.Dir(link.FilePath)
	if method == imported {
		return link, false
	}
	link.Confidence = 0.9
	if imported {
		meta := map[string]any{"go_selector": "example.com/" + path.Dir(file) + "::" + name}
		maps.Copy(meta, link.Meta)
		link.Origin, link.Meta = graph.OriginASTResolved, meta
	}
	return link, true
}

// differences returns the lines that got lacks and the ones it has in addition.
func (g graphLines) differences(got graphLines) (missing, extra []string) {
	left := map[string]int{}
	for _, line := range got.lines {
		left[line]++
	}
	for _, line := range g.lines {
		if stronger := g.stronger[line]; left[line] == 0 && left[stronger] > 0 {
			line = stronger
		}
		if left[line] == 0 {
			missing = append(missing, line)
			continue
		}
		left[line]--
	}
	for line, n := range left {
		for range n {
			extra = append(extra, line)
		}
	}
	slices.Sort(extra)
	return missing, extra
}

// The comparison of two startups may accept the stronger evidence of an argument
// that is itself the result of a call. It must see every other difference, or a
// lost link could hide behind it.
func TestStartupGraphComparisonSeesEveryOtherDifference(t *testing.T) {
	const newCart, total, variable = "shop/shelf0/shelf.go::NewCart", "shop/shelf1/shelf.go::Cart.Total", "shop/main.go::main#local:cart"
	nodes := []*graph.Node{
		{ID: newCart, Kind: graph.KindFunction, Name: "NewCart"},
		{ID: total, Kind: graph.KindMethod, Name: "Total"},
		{ID: variable, Kind: graph.KindVariable, Name: "cart"},
	}
	link := func(from, to, file string, kind graph.EdgeKind) graph.Edge {
		return graph.Edge{From: from, To: to, Kind: kind, FilePath: file, Line: 13, Origin: graph.OriginASTInferred, Meta: map[string]any{"arg_position": 0}}
	}
	byReceiver := func(link graph.Edge) graph.Edge {
		link.Confidence = 0.9
		return link
	}
	byImport := func(link graph.Edge, selector string) graph.Edge {
		link.Origin, link.Confidence = graph.OriginASTResolved, 0.9
		link.Meta = map[string]any{"arg_position": 0, "go_selector": selector}
		return link
	}
	const fill, withTotal, selector = "shop/shelf0/shelf.go::Fill#param:c", "shop/shelf1/shelf.go::Cart.totalWith#param:extra", "example.com/shop/shelf0::Fill"
	imported := link(newCart, fill, "shop/main.go", graph.EdgeArgOf)
	received := link(total, withTotal, "shop/shelf1/shelf.go", graph.EdgeArgOf)
	links := []graph.Edge{
		imported,
		received,
		link(variable, fill, "shop/main.go", graph.EdgeArgOf),
		link(newCart, fill, "shop/main.go", graph.EdgeCalls),
	}
	graphOf := func(links ...graph.Edge) graphLines {
		edges := make([]*graph.Edge, len(links))
		for i := range links {
			edges[i] = &links[i]
		}
		return linesOf(nodes, edges)
	}
	want := graphOf(links...)
	// with is the graph with another link in place of link i.
	with := func(i int, other graph.Edge) graphLines {
		changed := slices.Clone(links)
		changed[i] = other
		return graphOf(changed...)
	}
	requireDifference := func(got graphLines, missing, extra int, what string) {
		t.Helper()
		lacks, adds := want.differences(got)
		require.Len(t, lacks, missing, "%s: missing", what)
		require.Len(t, adds, extra, "%s: extra", what)
	}

	requireDifference(want, 0, 0, "the same graph")
	requireDifference(with(0, byImport(imported, selector)), 0, 0, "a result proven through the import")
	requireDifference(with(1, byReceiver(received)), 0, 0, "a result proven through the receiver")

	requireDifference(with(0, byReceiver(imported)), 1, 1, "an imported function without the import")
	requireDifference(with(0, byImport(imported, "example.com/shop/shelf0::NewCart")), 1, 1, "the import of another function")
	requireDifference(with(1, byImport(received, selector)), 1, 1, "a method with an import")
	requireDifference(with(2, byImport(links[2], selector)), 1, 1, "stronger evidence for a variable")
	requireDifference(with(3, byImport(links[3], selector)), 1, 1, "stronger evidence for a call")
	requireDifference(graphOf(append(slices.Clone(links), byImport(imported, selector))...), 0, 1, "a link in both forms")
	for i := range links {
		requireDifference(graphOf(slices.Delete(slices.Clone(links), i, i+1)...), 1, 0, "a lost link")
	}
	lacks, adds := with(0, byImport(imported, selector)).differences(want)
	require.Len(t, lacks, 1, "weaker evidence: missing")
	require.Len(t, adds, 1, "weaker evidence: extra")

	for i, forms := range [][]graph.Edge{{imported, byImport(imported, selector)}, {received, byReceiver(received)}} {
		for _, form := range forms {
			for n := range reflect.TypeFor[graph.Edge]().NumField() {
				changed := form
				field, name := reflect.ValueOf(&changed).Elem().Field(n), reflect.TypeFor[graph.Edge]().Field(n).Name
				switch field.Kind() {
				case reflect.String:
					field.SetString(field.String() + "x")
				case reflect.Int:
					field.SetInt(field.Int() + 1)
				case reflect.Float64:
					field.SetFloat(field.Float() + 0.05)
				case reflect.Bool:
					field.SetBool(!field.Bool())
				case reflect.Map:
					changed.Meta = maps.Clone(form.Meta)
					changed.Meta["arg_position"] = 1
				default:
					t.Fatalf("no other value for the link's %s", name)
				}
				requireDifference(with(i, changed), 1, 1, "another "+name)
			}
		}
	}

	renamed := *nodes[0]
	renamed.Name = "OpenCart"
	nodes = []*graph.Node{&renamed, nodes[1], nodes[2]}
	requireDifference(graphOf(links...), 1, 1, "another node")
	nodes = nodes[1:]
	requireDifference(graphOf(links...), 1, 0, "a lost node")
}

// writeShelfRepository writes a small Go module whose packages build on each
// other, with everything the later startup steps derive links from: interfaces
// and their implementations, an override through an embedded type, field reads
// and writes, a started process, tests, and a call into a module from outside.
//
// It passes no function as a value, so an argument that comes from a function is
// always the result of a call.
func writeShelfRepository(t *testing.T) string {
	t.Helper()
	const shelf = `package shelfN

import (
	"errors"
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
	d.path = "shelfN.json"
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
		fill := strings.NewReplacer("PREVIMPORT", prevImport, "PREVCALL", prevCall, "shelfN", fmt.Sprintf("shelf%d", n))
		write(fmt.Sprintf("shelf%d/shelf.go", n), fill.Replace(shelf))
		write(fmt.Sprintf("shelf%d/shelf_test.go", n), fill.Replace(shelfTest))
		fmt.Fprintf(&imports, "\t\"example.com/shop/shelf%d\"\n", n)
		fmt.Fprintf(&calls, "\t_ = shelf%d.Fill(shelf%d.NewCart(shelf%d.NewDisk()), nil)\n", n, n, n)
	}
	write("main.go", "package main\n\nimport (\n"+imports.String()+"\n\t\"example.org/label\"\n)\n\nfunc main() {\n"+calls.String()+"\tlabel.Print()\n}\n")
	return repo
}

// A refused write must not show in the graph a startup ends with: the warmup
// repeats the refused pass before any later step reads its links. If only the
// dataflow step after the pass lost a write, that step makes up for it alone.
func TestRefusedStartupWriteLeavesTheSameGraph(t *testing.T) {
	t.Setenv("GORTEX_PARSER_ISOLATION", "0")
	t.Setenv("GORTEX_RESOLVE_CHUNK_SIZE", "16")
	repo := writeShelfRepository(t)
	normal := runColdStart(t, repo, refuseNone)
	require.NoError(t, normal.warmup.resolveErr)
	require.Empty(t, normal.reports())
	require.Equal(t, 1, normal.derivedPasses(), "a startup without a refusal must not repeat its derived steps")
	require.Greater(t, normal.readyBatches, int64(4), "the refused batch needs written ones before it and unwritten ones after it")
	require.Greater(t, normal.batches, normal.readyBatches, "the pass must still write after its references became queryable")
	want := normal.graph()
	var kinds []graph.EdgeKind
	for _, e := range normal.store.AllEdges() {
		kinds = append(kinds, e.Kind)
	}
	derived := []graph.EdgeKind{graph.EdgeImplements, graph.EdgeOverrides, graph.EdgeTests, graph.EdgeAccessesField, graph.EdgeExecutesProcess}
	require.Subset(t, slices.Compact(slices.Sorted(slices.Values(kinds))), derived, "the repository must give the later steps links to derive")

	for name, refuse := range map[string]refusal{
		"first":             refuseBatch(1),
		"middle":            refuseBatch(normal.readyBatches / 2),
		"last before ready": refuseBatch(normal.readyBatches),
		"first after ready": refuseBatch(normal.readyBatches + 1),
		"dataflow":          refuseFirst(toParameter),
	} {
		t.Run(name, func(t *testing.T) {
			start := runColdStart(t, repo, refuse)
			repeats := 1
			if name == "dataflow" {
				repeats = 0
			}
			require.Len(t, start.reports(), 1)
			require.Len(t, start.logs.FilterMessage("daemon: the store refused a write of a startup resolve pass; repeating the pass").All(), repeats)
			assert.NoError(t, start.warmup.resolveErr)
			assert.Equal(t, normal.resolvePasses()+repeats, start.resolvePasses())
			assert.Equal(t, 1, start.derivedPasses())
			missing, extra := want.differences(start.graph())
			assert.Empty(t, missing, "missing after the refused write")
			assert.Empty(t, extra, "added by the refused write")
		})
	}
}

// The dataflow step can lose many links with one refused write. If the store
// refuses its second try as well, the startup repeats the whole pass once and then
// ends incomplete. Every pass reports that twice, not once for each link: the step
// itself, and the startup that repeats the pass or ends incomplete.
func TestLostArgumentLinksAreReportedOncePerPass(t *testing.T) {
	t.Setenv("GORTEX_PARSER_ISOLATION", "0")
	repo := writeShelfRepository(t)
	normal := runColdStart(t, repo, refuseNone)
	var lost atomic.Int64
	start := runColdStart(t, repo, func(_ int64, moves []move) bool {
		if !slices.ContainsFunc(moves, toParameter) {
			return false
		}
		lost.Add(int64(len(moves)))
		return true
	})
	require.ErrorIs(t, start.warmup.resolveErr, resolver.ErrReindexWriteRefused)
	require.Equal(t, normal.resolvePasses()+1, start.resolvePasses(), "the repeat must end after a second refusal")
	reports := start.reports()
	require.Len(t, reports, 2*start.resolvePasses())
	require.Greater(t, lost.Load(), int64(10*len(reports)))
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
	retry(func(_ int64, moves []move) bool { return slices.ContainsFunc(moves, toOutsideCall) })
	requireComplete(false, "after a retry that lost a derived link")
	retry(refuseNone)
	requireComplete(true, "after a retry without a refusal")
	missing, extra := want.differences(start.graph())
	assert.Empty(t, missing, "missing after the retry")
	assert.Empty(t, extra, "added by the retry")
}

func TestRefusedDerivedWriteLeavesTheSameGraph(t *testing.T) {
	t.Setenv("GORTEX_PARSER_ISOLATION", "0")
	repo := writeShelfRepository(t)
	want := runColdStart(t, repo, refuseNone).graph()

	start := runColdStart(t, repo, refuseFirst(toOutsideCall))
	require.EqualValues(t, 1, start.store.refused.Load())
	require.EqualValues(t, 1, start.store.Store.RefusedRebinds(), "the busy writer must make the store drop the write")
	missing, extra := want.differences(start.graph())
	assert.Empty(t, missing, "missing after the refused write")
	assert.Empty(t, extra, "added by the refused write")
	assert.NoError(t, start.warmup.resolveErr)
	assert.Equal(t, 2, start.derivedPasses())
	assert.Len(t, start.reports(), 1)
	controller := &realController{graph: start.store}
	publishWarmupCompletion(t.Context(), start.state, controller, start.logger, indexer.NewViewBuildGate(), start.warmup, time.Millisecond, time.Second)
	assert.True(t, controller.IsEnriched())
	assert.False(t, controller.WarmupIncomplete())
}

func TestStartupThatKeepsLosingDerivedLinksStaysIncomplete(t *testing.T) {
	t.Setenv("GORTEX_PARSER_ISOLATION", "0")
	repo := writeShelfRepository(t)
	want := runColdStart(t, repo, refuseNone).graph()

	start := runColdStart(t, repo, func(_ int64, moves []move) bool { return slices.ContainsFunc(moves, toOutsideCall) })
	require.ErrorIs(t, start.warmup.resolveErr, resolver.ErrReindexWriteRefused)
	require.Equal(t, 2, start.derivedPasses())
	require.EqualValues(t, 2, start.store.Store.RefusedRebinds(), "the busy writer must make the store drop both writes")
	controller := &realController{graph: start.store}
	publishWarmupCompletion(t.Context(), start.state, controller, start.logger, indexer.NewViewBuildGate(), start.warmup, time.Millisecond, time.Second)
	_, owed := graph.FindRepoWork(start.store.RepoWork(""), graph.RepoWorkGlobalPasses)
	require.True(t, owed)
	require.False(t, controller.IsEnriched())
	require.True(t, controller.WarmupIncomplete())
	require.Equal(t, derivedIncompleteRetrying, start.warmup.incompleteReason(true))
	require.True(t, start.state.multiIndexer.RelationsPending())

	quick, later := warmupCatchupRetryDelays, derivedCatchupRetryDelays
	warmupCatchupRetryDelays, derivedCatchupRetryDelays = []time.Duration{0}, []time.Duration{0}
	t.Cleanup(func() { warmupCatchupRetryDelays, derivedCatchupRetryDelays = quick, later })
	start.store.refuse.Store(refusal(func(_ int64, moves []move) bool {
		return start.derivedPasses() < 3 && slices.ContainsFunc(moves, toOutsideCall)
	}))
	retryWarmupCatchup(t.Context(), start.state, controller, start.logger, start.warmup, time.Now(), catchupRetryDelays(start.warmup))
	require.Equal(t, 4, start.derivedPasses())
	require.Equal(t, 2, start.logs.FilterMessage("indexer: startup derivation retry released mutation admission").Len())
	require.Zero(t, start.logs.FilterMessage("indexer: startup resolve retry released mutation admission").Len(), "the catch-up must not resolve references again")
	require.Zero(t, start.logs.FilterMessageSnippet("the retry does not correct references").Len())
	require.EqualValues(t, 3, start.store.Store.RefusedRebinds())
	require.Len(t, start.store.budgets, 3, "the repeat and both catch-ups must have a budget")
	for _, budget := range start.store.budgets {
		require.LessOrEqual(t, budget, testRetryBudget)
	}
	require.True(t, controller.IsEnriched())
	require.False(t, controller.WarmupIncomplete())
	require.False(t, start.state.multiIndexer.RelationsPending())
	missing, extra := want.differences(start.graph())
	assert.Empty(t, missing, "missing after the retry")
	assert.Empty(t, extra, "added by the retry")
}

func TestCatchupWithoutLostDerivedLinksKeepsItsWaits(t *testing.T) {
	t.Setenv("GORTEX_PARSER_ISOLATION", "0")
	start := runColdStart(t, writeShelfRepository(t), refuseNone)
	require.NoError(t, start.warmup.resolveErr)
	start.warmup.resolveErr = resolver.ErrReindexWriteRefused
	controller := &realController{graph: start.store}
	require.Equal(t, warmupCatchupRetryDelays, catchupRetryDelays(start.warmup))
	retryWarmupCatchup(t.Context(), start.state, controller, start.logger, start.warmup, time.Now(), []time.Duration{0})
	require.True(t, controller.IsEnriched())
	require.Empty(t, start.store.budgets)
}

func TestRefusedDerivedWriteOfAChangedFileLeavesTheSameGraph(t *testing.T) {
	t.Setenv("GORTEX_PARSER_ISOLATION", "0")
	repo := writeShelfRepository(t)
	main := filepath.Join(repo, "main.go")
	before, err := os.ReadFile(main)
	require.NoError(t, err)
	after := append(slices.Clone(before), "\nfunc again() { label.Print() }\n"...)
	written := time.Now().Add(-time.Hour)
	write := func(body []byte, at time.Time) {
		require.NoError(t, os.WriteFile(main, body, 0o644))
		require.NoError(t, os.Chtimes(main, at, at))
	}
	restart := func(t *testing.T, refuse refusal) *coldStart {
		write(before, written)
		dir := t.TempDir()
		t.Run("first", func(t *testing.T) { runStart(t, dir, repo, refuseNone, false) })
		write(after, written.Add(time.Minute))
		start := runStart(t, dir, repo, refuse, true)
		require.Equal(t, 1, start.logs.FilterMessage("daemon: exact warm derived passes complete").Len())
		return start
	}
	exactPasses := func(start *coldStart) int {
		return start.logs.FilterMessage("incremental derived passes complete").Len()
	}
	normal := restart(t, refuseNone)
	require.Empty(t, normal.reports())
	want := normal.graph()

	start := restart(t, refuseFirst(toOutsideCall))
	require.EqualValues(t, 1, start.store.refused.Load())
	missing, extra := want.differences(start.graph())
	assert.Empty(t, missing, "missing after the refused write")
	assert.Empty(t, extra, "added by the refused write")
	assert.NoError(t, start.warmup.resolveErr)
	assert.Equal(t, exactPasses(normal)+1, exactPasses(start))
	assert.Len(t, start.reports(), 1)
}

func TestRefusedDerivedWriteOfALateRepository(t *testing.T) {
	lateStartEnv(t)
	first, late := writeCallRepository(t, "first"), writeShelfRepository(t)
	want := graphOfOneStart(t, first, late)
	for name, persistent := range map[string]bool{"once": false, "every time": true} {
		t.Run(name, func(t *testing.T) {
			refuse := refuseFirst(toOutsideCall)
			if persistent {
				refuse = func(_ int64, moves []move) bool { return slices.ContainsFunc(moves, toOutsideCall) }
			}
			store := newRefusingWriteStore(openWarmupWorkStore(t), refuse)
			s := newLateStartOn(t, store.Store, store, lateStartConfig(t, first))
			s.at("end_batch", func() { s.add(t, late) })
			s.run(context.Background(), t)
			require.Equal(t, 1, s.lateRounds())
			if persistent {
				require.EqualValues(t, 2, store.refused.Load())
				require.ErrorIs(t, s.warmup.resolveErr, resolver.ErrReindexWriteRefused)
				require.True(t, s.mi.RelationsPending())
				store.refuse.Store(refusal(refuseNone))
				controller := &realController{graph: store}
				retryWarmupCatchup(t.Context(), s.state, controller, s.logger, s.warmup, time.Now(), []time.Duration{0})
				require.True(t, controller.IsEnriched())
			} else {
				require.EqualValues(t, 1, store.refused.Load())
				require.NoError(t, s.warmup.resolveErr)
			}
			require.False(t, s.mi.RelationsPending())
			s.assertGraph(t, want)
		})
	}
}
