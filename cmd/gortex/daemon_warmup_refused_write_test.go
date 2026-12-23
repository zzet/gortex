package main

import (
	"context"
	"fmt"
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
)

// refusingWriteStore refuses one batch of rebound references, as the store does
// when its writer stays busy for longer than a rebind waits. Batches count from
// the first scan for unresolved references.
type refusingWriteStore struct {
	*store_sqlite.Store
	refuse  int64
	scanned atomic.Bool
	batches atomic.Int64
}

func (s *refusingWriteStore) BeginUnresolvedEdgeScan(ctx context.Context) (graph.UnresolvedEdgeScan, error) {
	s.scanned.Store(true)
	return s.Store.BeginUnresolvedEdgeScan(ctx)
}

func (s *refusingWriteStore) ReindexEdges(batch []graph.EdgeReindex) { s.ReindexEdgesApplied(batch) }

func (s *refusingWriteStore) ReindexEdgesApplied(batch []graph.EdgeReindex) bool {
	return s.ReindexEdgesTryApplied(batch, 0)
}

func (s *refusingWriteStore) ReindexEdgesTryApplied(batch []graph.EdgeReindex, maxWait time.Duration) bool {
	if len(batch) > 0 && s.scanned.Load() && s.batches.Add(1) == s.refuse {
		return false
	}
	return s.Store.ReindexEdgesTryApplied(batch, maxWait)
}

// coldStart is one daemon start over a repository its store does not know yet.
type coldStart struct {
	// graph has one sorted line per node and link, with everything the store
	// keeps about it.
	graph []string
	// readyBatches is how many batches the pass had written when its references
	// became queryable.
	readyBatches int64
	warmup       *warmupTimings
	logs         *observer.ObservedLogs
}

func runColdStart(t *testing.T, repo string, refuse int64) coldStart {
	t.Helper()
	dir := t.TempDir()
	backend, err := store_sqlite.Open(filepath.Join(dir, "store.sqlite"))
	require.NoError(t, err)
	defer func() { require.NoError(t, backend.Close()) }()
	store := &refusingWriteStore{Store: backend, refuse: refuse}
	cm, err := config.NewConfigManager(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	require.NoError(t, cm.Global().AddRepo(config.RepoEntry{Path: repo}))
	core, logs := observer.New(zap.InfoLevel)
	logger := zap.New(core)
	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	idx := indexer.New(store, reg, config.Default().Index, logger)
	mi := indexer.NewMultiIndexer(store, reg, idx.Search(), cm, logger)
	defer func() { require.NoError(t, mi.Close(context.Background())) }()

	start := coldStart{logs: logs}
	state := &daemonState{graph: store, indexer: idx, multiIndexer: mi, configManager: cm}
	mw, warmup := warmupDaemonState(state, logger, func() {
		if start.readyBatches == 0 {
			start.readyBatches = store.batches.Load()
		}
	})
	if mw != nil {
		require.NoError(t, mw.Stop())
	}
	require.NotNil(t, warmup)
	start.warmup = warmup
	for _, n := range store.AllNodes() {
		start.graph = append(start.graph, fmt.Sprintf("node %+v", *n))
	}
	for _, e := range store.AllEdges() {
		start.graph = append(start.graph, fmt.Sprintf("link %+v", *e))
	}
	slices.Sort(start.graph)
	return start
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
// and writes, an environment variable, a started process and tests.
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
	Path() string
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
	write("go.mod", "module example.com/shop\n\ngo 1.22\n")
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
	write("main.go", "package main\n\nimport (\n"+imports.String()+")\n\nfunc main() {\n"+calls.String()+"}\n")
	return repo
}

// A refused write must not show in the graph a startup ends with: the warmup
// repeats the refused pass before any later step reads its links.
func TestRefusedStartupWriteLeavesTheSameGraph(t *testing.T) {
	t.Setenv("GORTEX_PARSER_ISOLATION", "0")
	t.Setenv("GORTEX_RESOLVE_CHUNK_SIZE", "16")
	repo := writeShelfRepository(t)
	want := runColdStart(t, repo, 0)
	require.NoError(t, want.warmup.resolveErr)
	require.Greater(t, want.readyBatches, int64(4), "the refused batch needs written ones before it and unwritten ones after it")
	links := strings.Join(want.graph, "\n")
	for _, kind := range []graph.EdgeKind{graph.EdgeImplements, graph.EdgeOverrides, graph.EdgeTests, graph.EdgeAccessesField, graph.EdgeReadsEnv, graph.EdgeExecutesProcess} {
		require.Contains(t, links, "Kind:"+string(kind)+" ", "the repository must give the later steps something to derive")
	}

	for name, refuse := range map[string]int64{"first": 1, "middle": want.readyBatches / 2, "last": want.readyBatches} {
		t.Run(name, func(t *testing.T) {
			got := runColdStart(t, repo, refuse)
			require.Len(t, got.logs.FilterMessage("daemon: the store refused a write of a startup resolve pass; repeating the pass").All(), 1)
			assert.NoError(t, got.warmup.resolveErr)
			assert.Empty(t, onlyIn(want.graph, got.graph), "missing after the refused write")
			assert.Empty(t, onlyIn(got.graph, want.graph), "added by the refused write")
		})
	}
}
