//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
)

// The paired controls also run against the recovery-only baseline. The
// default physical admission benchmark lives in physical_batch_benchmark_test.go.
type batchBenchShape struct {
	name              string
	files, kib, hunks int
	split             bool
}

var batchBenchCommits = []batchBenchShape{
	{"1x4KiB", 1, 4, 1, false},
	{"10x4KiB", 10, 4, 1, false},
	{"10x256KiB", 10, 256, 1, false},
	{"10x4KiB_10dirs", 10, 4, 1, true},
}

func BenchmarkBatchTransactionCommit(b *testing.B) {
	for _, selection := range []string{"primary", "routed"} {
		for _, shape := range batchBenchCommits {
			b.Run(selection+"/"+shape.name, func(b *testing.B) {
				runBatchBench(b, func(t *batchBench) {
					f := newBatchBenchFixture(t, shape, selection == "primary")
					f.requireRoute = selection == "routed"
					f.public(t, false, "committed", "committed")
					f.checkCommit(t, selection == "routed")
					f.checkFiles(t, shape.files, shape.files)
				})
			})
		}
	}
}

func BenchmarkBatchTransactionReplay(b *testing.B) {
	for _, phase := range []string{"prepared_before", "prepared_after", "committed_pending"} {
		for _, action := range []string{"status", "replay"} {
			b.Run("routed/"+phase+"/"+action, func(b *testing.B) {
				runBatchBench(b, func(t *batchBench) {
					f := newBatchBenchFixture(t, batchBenchCommits[1], false)
					f.interruptV1(t, phase)
					f.restart(t)
					statusOnly := action == "status"
					status, disk := "committed", "committed"
					after := len(f.files)
					if phase == "prepared_before" {
						after = 0
						status, disk = "aborted", "unchanged"
					}
					if statusOnly && phase != "committed_pending" {
						status, disk = "prepared", "unknown"
					}
					payload := f.public(t, statusOnly, status, disk)
					if statusOnly {
						_, live := f.srv.batchTransactions.Load(f.id)
						require.False(t, live, "status must not recover or own publication")
						if phase == "committed_pending" {
							require.Equal(t, "untracked", payload["graph_status"])
						}
						f.checkTickets(t, 0)
					} else {
						if phase != "committed_pending" {
							require.Equal(t, true, payload["recovered"])
						}
						f.checkVerdict(t, status, disk)
					}
					f.checkFiles(t, after, 0)
				})
			})
		}
	}
}

// Close each iteration's workers and store before the next timed request.
// B.Cleanup alone would leave every preceding coordinator polling in the background.
type batchBench struct {
	*testing.B
	cleanups   []func()
	instrument bool
	totals     map[string]float64
}

func (t *batchBench) Cleanup(fn func()) { t.cleanups = append(t.cleanups, fn) }

func (t *batchBench) close() {
	for len(t.cleanups) > 0 {
		i := len(t.cleanups) - 1
		fn := t.cleanups[i]
		t.cleanups = t.cleanups[:i]
		fn()
	}
}

func runBatchBench(b *testing.B, run func(*batchBench)) {
	b.StopTimer()
	b.Setenv("GORTEX_TOOLS", "facade-v1")
	b.Setenv(batchTransactionDirEnv, filepath.Join(b.TempDir(), "transactions"))
	t := &batchBench{B: b, instrument: os.Getenv("GORTEX_BATCH_BENCH_INSTRUMENT") == "1", totals: make(map[string]float64)}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		func() { defer t.close(); run(t) }()
	}
	for unit, total := range t.totals {
		b.ReportMetric(total/float64(b.N), unit+"/op")
	}
}

type batchBenchFile struct {
	name, before, after string
	entry               os.FileInfo
}

type batchBenchFixture struct {
	*realCheckoutMutationFixture
	root, id     string
	files        []batchBenchFile
	changes      []any
	openGraph    func()
	requireRoute bool
}

func newBatchBenchFixture(t *batchBench, shape batchBenchShape, primary bool) *batchBenchFixture {
	id, err := normalizeBatchTransactionID("")
	require.NoError(t, err)
	f := &batchBenchFixture{id: id}
	for i := range shape.files {
		name := fmt.Sprintf("member%02d.go", i)
		if shape.split {
			name = fmt.Sprintf("dir%02d/%s", i, name)
		}
		symbol := func(h int) string { return fmt.Sprintf("BatchMember%02dV%02d", i, h) }
		before := "package repo\n\nfunc " + symbol(0) + "() {}\n\n// "
		before += strings.Repeat("x", shape.kib*1024-len(before)-1) + "\n"
		f.files = append(f.files, batchBenchFile{name: name, before: before, after: strings.Replace(before, symbol(0), symbol(shape.hunks), 1)})
		for h := range shape.hunks {
			f.changes = append(f.changes, map[string]any{"op": "edit_file", "path": "repo/" + name, "old_string": symbol(h), "new_string": symbol(h + 1)})
		}
	}
	f.realCheckoutMutationFixture = newRealCheckoutMutationFixtureWithSetup(t, nil, func(_ *indexer.CheckoutLifecycle, worktree string) {
		for _, root := range []string{worktree, filepath.Join(filepath.Dir(worktree), "repo")} {
			for _, file := range f.files {
				path := filepath.Join(root, file.name)
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, []byte(file.before), 0o644))
			}
		}
	})
	f.root = f.worktree
	if primary {
		f.root = f.primary
	}
	f.srv.editAckMode = config.EditAckLocal
	t.Cleanup(f.srv.DrainBackground)
	f.captureEntries(t)
	return f
}

func (f *batchBenchFixture) captureEntries(t *batchBench) {
	for i, file := range f.files {
		// Pin identity on the open handle. Windows path-based FileInfo can
		// defer loading its file index until SameFile, after the rename.
		handle, err := os.Open(filepath.Join(f.root, file.name))
		require.NoError(t, err)
		entry, err := handle.Stat()
		closeErr := handle.Close()
		require.NoError(t, err)
		require.NoError(t, closeErr)
		f.files[i].entry = entry
	}
}

// Replay retains the real catalog and coordinator, but no transaction state,
// view pins, in-memory ACK or publication ticket from the original server.
func (f *batchBenchFixture) restart(t *batchBench) {
	s := NewServer(query.NewEngine(f.store), f.store, nil, nil, zap.NewNop(), nil, MultiRepoOptions{
		MultiIndexer: f.srv.multiIndexer, ConfigManager: f.srv.configManager, EditAckMode: config.EditAckLocal,
	})
	t.Cleanup(s.DrainBackground)
	s.SetMaterializer(f.srv.materializer)
	s.lifecycle = f.srv.lifecycle
	f.srv = s
	f.captureEntries(t)
}

func (f *batchBenchFixture) request(statusOnly bool) mcplib.CallToolRequest {
	req := mcplib.CallToolRequest{}
	req.Params.Name = "edit"
	args := worktreeBatchArgs(f.changes, f.id)
	if statusOnly {
		delete(args, "changes")
		args["options"].(map[string]any)["status_only"] = true
	} else if f.requireRoute {
		args["require_fresh"] = true
	}
	req.Params.Arguments = args
	return req
}

func (f *batchBenchFixture) public(t *batchBench, statusOnly bool, status, disk string) map[string]any {
	tool := f.srv.mcpServer.GetTool("edit")
	require.NotNil(t, tool)
	req := f.request(statusOnly)
	ctx := WithSessionCWD(WithSessionID(t.Context(), "batch-benchmark"), f.root)
	ctx, m := f.meter(t, ctx)
	t.StartTimer()
	m.begin()
	result, err := tool.Handler(ctx, req)
	m.end()
	t.StopTimer()
	require.NoError(t, err)
	payload := lifecycleResultPayload(t, result)
	require.Equal(t, f.id, payload["transaction_id"])
	require.Equal(t, status, payload["status"], "%+v", payload)
	require.Equal(t, disk, payload["disk_status"])
	if f.root == f.worktree {
		require.Equal(t, f.checkoutID, payload["checkout_id"])
	}
	m.report(t, ctx)
	return payload
}

// Stop after production durability operations, not synthetic journal writes.
// The handler may recover a panic itself, so also check the exact persisted cut.
func (f *batchBenchFixture) interruptV1(t *batchBench, phase string) {
	// Only the interrupted original needs a route. Replay follows its journal.
	f.requireRoute = true
	defer func() { f.requireRoute = false }()
	s := f.srv
	ops := s.batchDurability()
	var journals int
	hit := false
	s.batchDurabilityOverride = &batchDurabilityOps{syncDirectory: func(path string) error {
		if err := ops.syncDirectory(path); err != nil {
			return err
		}
		if path == batchTransactionRoot() {
			journals++
		}
		if (phase == "prepared_before" && journals == 2) || (phase == "prepared_after" && path == f.root) || (phase == "committed_pending" && journals == 3) {
			hit = true
			panic("benchmark journal interruption")
		}
		return nil
	}}
	s.ToolCallTimeout = -1
	func() {
		defer func() {
			if p := recover(); p != nil {
				require.Equal(t, "benchmark journal interruption", p)
			}
		}()
		ctx := WithSessionCWD(WithSessionID(t.Context(), "batch-benchmark"), f.root)
		_, _ = s.mcpServer.GetTool("edit").Handler(ctx, f.request(false))
	}()
	require.True(t, hit, "missing journal interruption: %s", phase)
	receipt := f.manifest(t)
	require.Equal(t, 1, receipt.Version)
	require.Positive(t, receipt.CheckoutGeneration)
	require.NotEmpty(t, receipt.HeadCommit)
	if phase == "committed_pending" {
		require.Equal(t, "committed", receipt.Status)
		require.Equal(t, "pending", receipt.GraphStatus)
	} else {
		require.Equal(t, "prepared", receipt.Status)
	}
	f.checkTickets(t, 0)
}

func (f *batchBenchFixture) manifest(t *batchBench) batchTransactionReceipt {
	r, physical, found, err := readBatchJournal(f.id)
	require.NoError(t, err)
	require.True(t, found)
	if f.requireRoute || f.root == f.primary {
		require.Nil(t, physical, "v1 control admitted a physical batch")
	}
	require.Len(t, r.Files, len(f.files))
	require.Equal(t, string(config.EditAckLocal), r.AckMode)
	return r
}

func (f *batchBenchFixture) checkFiles(t *batchBench, after, changed int) {
	other := f.primary
	if f.root == other {
		other = f.worktree
	}
	for i, file := range f.files {
		path := filepath.Join(f.root, file.name)
		current, err := os.Lstat(path)
		require.NoError(t, err)
		require.Equal(t, i >= changed, os.SameFile(file.entry, current), "unexpected replacement at %s", path)
		require.Equal(t, file.entry.Mode(), current.Mode(), path)
		expected := file.before
		if i < after {
			expected = file.after
		}
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, expected, string(data), path)
		untouched, err := os.ReadFile(filepath.Join(other, file.name))
		require.NoError(t, err)
		require.Equal(t, file.before, string(untouched), "sibling changed: %s", file.name)
	}
}

func (f *batchBenchFixture) checkTickets(t *batchBench, want int) {
	n := 0
	f.srv.mutationReceipts.Range(func(_, _ any) bool { n++; return true })
	require.Equal(t, want, n, "unexpected publication count")
}

func (f *batchBenchFixture) checkCommit(t *batchBench, active bool) {
	value, ok := f.srv.batchTransactions.Load(f.id)
	require.True(t, ok)
	state := value.(*batchTransactionState)
	ack := f.srv.batchAcknowledgement(state)
	require.NotNil(t, ack.Snapshot)
	require.EqualValues(t, len(f.files)+1, ack.Snapshot.DiskWrite.Completed, "forward installs plus one directory-sync barrier")
	require.EqualValues(t, 1, ack.Snapshot.TicketAdmission.Completed)
	r := state.snapshot()
	require.Len(t, r.Results, len(f.changes))
	for _, result := range r.Results {
		require.Equal(t, "applied", result.Status)
	}
	require.Equal(t, active, r.CheckoutGeneration > 0, "wrong admitted generation")
	if !active {
		require.Zero(t, r.CheckoutGeneration)
	}
	f.checkVerdict(t, "committed", "committed")
}

func (f *batchBenchFixture) checkVerdict(t *batchBench, status, disk string) {
	value, ok := f.srv.batchTransactions.Load(f.id)
	require.True(t, ok)
	state := value.(*batchTransactionState)
	r := state.snapshot()
	require.Equal(t, status, r.Status, "%+v", r)
	require.Equal(t, disk, r.DiskStatus)
	if status == "committed" {
		require.Empty(t, r.Error)
		expected := 1
		if f.root == f.primary {
			expected = len(f.files)
		}
		f.checkTickets(t, expected)
		tickets := make(map[string]*mutationReceipt, expected)
		for _, file := range r.Files {
			ticket, found := f.srv.mutationReceipts.Load(file.ReindexReceipt)
			require.True(t, found, "missing live ticket for %s", file.Path)
			tickets[file.ReindexReceipt] = ticket.(*mutationReceipt)
		}
		require.Len(t, tickets, expected)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		start := time.Now()
		if f.openGraph != nil {
			f.openGraph()
		}
		for _, ticket := range tickets {
			select {
			case <-ticket.done:
			case <-ctx.Done():
				t.Fatal("batch publication timed out")
			}
		}
		if t.instrument {
			t.totals["graph-wait-ns"] += float64(time.Since(start))
		}
		require.Eventually(t, func() bool { return !state.ownsPublication() }, 30*time.Second, time.Millisecond)
		require.Equal(t, "fresh", state.snapshot().GraphStatus)
		if f.root == f.worktree {
			route, found, err := f.store.Catalog().GetCheckoutRoute(t.Context(), f.checkoutID)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, store_sqlite.RouteActive, route.State)
			require.Positive(t, route.DirtyGenerationID)
		}
	} else {
		f.checkTickets(t, 0)
	}
	persisted := f.manifest(t)
	require.Equal(t, status, persisted.Status)
	require.Equal(t, disk, persisted.DiskStatus)
	if status == "committed" {
		require.Equal(t, "fresh", persisted.GraphStatus)
	}
}
