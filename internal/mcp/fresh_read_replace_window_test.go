//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// freshReplaceHoldFor ends a held window on its own, so a read that waits for
// the window answers after it and a failing test does not hang.
const freshReplaceHoldFor = time.Second

// freshReplaceMaxFile is the size over which the fixture's indexer skips a
// file: it drops the file's rows and then records why.
const freshReplaceMaxFile = 1 << 10

// quietTierWatcher is a watcher with no outstanding tickets: the tier wait
// before the handler finds nothing pending, as it does when a re-index runs
// with no watcher ticket or opens after the wait.
type quietTierWatcher struct{ mutationTestWatcher }

func (quietTierWatcher) TierPaths() map[string]indexer.MutationTierState { return nil }

// freshReplaceFixture is a SQLite-backed server over main.go, whose Caller
// calls Target, and a hook that holds main.go's re-index inside its replace
// window until open is called. A replacement in one transaction is held before
// it, a file skipped for its size between its eviction and its re-add.
type freshReplaceFixture struct {
	s       *Server
	idx     *indexer.Indexer
	store   *store_sqlite.Store
	path    string
	other   string
	hold    atomic.Value // suffix of the file whose re-index is held
	ctx     context.Context
	entered chan struct{}
	release chan struct{}
	opened  sync.Once
}

func (f *freshReplaceFixture) open() { f.opened.Do(func() { close(f.release) }) }

func newFreshReplaceFixture(t *testing.T) *freshReplaceFixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	f := &freshReplaceFixture{path: filepath.Join(root, "main.go"), other: filepath.Join(root, "other.go"), entered: make(chan struct{}, 1), release: make(chan struct{})}
	f.hold.Store("main.go")
	require.NoError(t, os.WriteFile(f.path, []byte("package main\n\nfunc Target() {}\n\nfunc Caller() { Target() }\n"), 0o600))
	require.NoError(t, os.WriteFile(f.other, []byte("package main\n\nfunc Other() {}\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "remote.go"), []byte("package main\n\nfunc Remote() { Target() }\n"), 0o600))
	f.store, err = store_sqlite.Open(filepath.Join(t.TempDir(), "fresh.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, f.store.Close()) })
	cfg := config.Default().Index
	cfg.MaxFileSize = freshReplaceMaxFile
	f.idx = indexer.New(f.store, testRegistry(), cfg, zap.NewNop())
	t.Cleanup(f.idx.Close)
	_, err = f.idx.Index(root)
	require.NoError(t, err)
	f.s = NewServer(query.NewEngine(f.store), f.store, f.idx, nil, zap.NewNop(), nil)
	t.Cleanup(func() { f.s.queryLog.Close() })
	f.s.SetWatcher(quietTierWatcher{})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	const session = "fresh-replace-reader"
	require.NoError(t, f.s.ConnectSession(session, func([]byte) error { return nil }))
	t.Cleanup(func() { f.s.DisconnectSession(session) })
	f.ctx = f.s.WithClientSession(WithSessionID(ctx, session), session)
	f.s.NoteSessionToolPolicy(session, "all", "defer")
	require.NotNil(t, f.s.MCPServer().HandleMessage(f.ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"fresh-replace","version":"1"}}}`)))
	t.Cleanup(indexer.SetStructuralReplaceHookForTest(func(writer string, paths []string) {
		suffix, _ := f.hold.Load().(string)
		if (writer == "indexFile" || writer == "structuralBatch") && slices.ContainsFunc(paths, func(p string) bool { return strings.HasSuffix(p, suffix) }) {
			select {
			case f.entered <- struct{}{}:
			default:
			}
			<-f.release
		}
	}))
	t.Cleanup(f.open)
	return f
}

// replaceHeld saves main.go with a second caller and re-indexes it in the
// background with no watcher ticket. It returns once the re-index is held in
// main.go's window, and a channel closed when the re-index finishes.
func (f *freshReplaceFixture) replaceHeld() (<-chan struct{}, error) {
	return f.replaceFileHeld(f.path, "package main\n\nfunc Target() {}\n\nfunc Caller() { Target() }\n\nfunc Second() { Target() }\n")
}

func (f *freshReplaceFixture) replaceFileHeld(path, body string) (<-chan struct{}, error) {
	f.hold.Store(filepath.Base(path))
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		return nil, err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = f.idx.IndexFile(path)
	}()
	select {
	case <-f.entered:
		return done, nil
	case <-time.After(reindexGapBound):
		return done, errors.New("the re-index of " + filepath.Base(path) + " never reached its window")
	}
}

func (f *freshReplaceFixture) callers(t *testing.T) *mcplib.CallToolResult {
	t.Helper()
	return f.callersArgs(t, map[string]any{"require_fresh": true, "freshness_scope": "relations"})
}

func (f *freshReplaceFixture) callersArgs(t *testing.T, args map[string]any) *mcplib.CallToolResult {
	t.Helper()
	args["id"], args["format"], args["max_bytes"] = "main.go::Target", "json", 0
	res, err := externalVersionRegisteredCall(f.s, f.ctx, 7, "get_callers", args)
	require.NoError(t, err)
	require.NotNil(t, res)
	return res
}

// assertNoFreshTornRead holds the invariant: a fresh relation read never sees
// the middle of a replacement. A typed retriable refusal is allowed.
// (fresh:true beside graph_freshness:pending is the documented contract:
// fresh certifies the view wait, graph_freshness labels the relations.)
func assertNoFreshTornRead(t *testing.T, res *mcplib.CallToolResult) {
	t.Helper()
	text := resultText(res)
	if res.IsError {
		require.Contains(t, text, string(ErrCodeFileViewPending), "a refusal must be the typed pending answer: %s", text)
		return
	}
	body, err := sharedReceiptJSONBody(res)
	require.NoError(t, err, text)
	require.NotContains(t, string(body["caveat"]), "possible_extraction_gap", "the read saw main.go evicted: %s", text)
}

// assertOldNeverComplete holds that an answer without the call the edit added
// does not claim to be complete: a read can run once the rows are replaced and
// the added call is not bound yet.
func assertOldNeverComplete(t *testing.T, res *mcplib.CallToolResult, added string) {
	t.Helper()
	body, err := sharedReceiptJSONBody(res)
	require.NoError(t, err)
	var freshness struct {
		Complete bool `json:"complete"`
	}
	require.NoError(t, json.Unmarshal(body["freshness"], &freshness), resultText(res))
	if freshness.Complete {
		require.Contains(t, resultText(res), added)
	}
}

// Given a replacement of main.go held before its transaction, or inside it
// after the old rows are deleted, with no ticket pending at the tier wait, when
// callers of Target are read, then an ordinary read has the whole old answer
// and names main.go stale, and a read with require_fresh relations waits
// for the new file.
func TestFreshCallersNeverServeHalfReplacedFile(t *testing.T) {
	for _, held := range []string{"before the transaction", "inside the transaction"} {
		t.Run(held, func(t *testing.T) {
			f := newFreshReplaceFixture(t)
			if held == "inside the transaction" {
				f.hold.Store("no file")
				t.Cleanup(f.store.SetBatchWriteHookForTest(func(int, int) error {
					select {
					case f.entered <- struct{}{}:
						<-f.release
					default:
					}
					return nil
				}))
			}
			done, err := f.replaceHeld()
			require.NoError(t, err)
			require.NotNil(t, f.store.GetNode("main.go::Target"))
			require.Nil(t, f.store.GetNode("main.go::Second"))
			calls := 0
			for _, e := range f.store.GetInEdges("main.go::Target") {
				if e.Kind == graph.EdgeCalls {
					calls++
				}
			}
			require.Equal(t, 2, calls, "both calls stay readable until the commit")
			old := f.callersArgs(t, map[string]any{})
			require.Contains(t, resultText(old), "main.go::Caller")
			require.Contains(t, resultText(old), "remote.go::Remote")
			require.Contains(t, resultText(old), `"stale_files":[{"file":"main.go"}]`)
			assertOldNeverComplete(t, old, "main.go::Second")

			whole := false
			freshReadReplaceProbe = func() { whole = f.store.GetNode("main.go::Second") != nil }
			t.Cleanup(func() { freshReadReplaceProbe = nil })
			timer := time.AfterFunc(freshReplaceHoldFor, f.open)
			defer timer.Stop()

			res := f.callers(t)
			f.open()
			awaitGap(t, done, "the held re-index of main.go")
			assertNoFreshTornRead(t, res)
			require.False(t, res.IsError, "the window ended within the wait: %s", resultText(res))
			require.True(t, whole, "the read ran on the new file")
			assertOldNeverComplete(t, res, "main.go::Second")
		})
	}
}

// Given no window at the read's start, when a re-index of main.go evicts it
// after the read observed the windows and before its handler read, then that
// read is voided and replayed once the file is whole: one replay, no torn
// answer.
func TestFreshCallersReplayAReadAReplacementOverlapped(t *testing.T) {
	f := newFreshReplaceFixture(t)
	var (
		probes  int
		done    <-chan struct{}
		holdErr error
	)
	freshReadReplaceProbe = func() {
		probes++
		if probes == 1 {
			done, holdErr = f.replaceHeld()
		}
	}
	freshReadReplaceWaitHook = f.open
	t.Cleanup(func() { freshReadReplaceProbe, freshReadReplaceWaitHook = nil, nil })

	res := f.callers(t)
	require.NoError(t, holdErr)
	f.open()
	awaitGap(t, done, "the held re-index of main.go")
	assertNoFreshTornRead(t, res)
	require.False(t, res.IsError, "the replay read the whole file: %s", resultText(res))
	require.Equal(t, 2, probes, "the overlapped read is voided and replayed exactly once")
}

// Given a read voided because a re-index of main.go began during it, when the
// replay must wait for that re-index longer than a whole projection window,
// then the replay waits under the caller's ceiling and answers. The window
// the voided attempt started does not cut the replay's wait short.
func TestFreshCallersReplayWaitsPastTheVoidedProjectionWindow(t *testing.T) {
	f := newFreshReplaceFixture(t)
	var (
		probes  int
		done    <-chan struct{}
		holdErr error
		waits   atomic.Int32
		mu      sync.Mutex
		latched []time.Time // when each projection window started
		windows []time.Time // and its deadline
	)
	freshReadReplaceProbe = func() {
		probes++
		if probes == 1 {
			done, holdErr = f.replaceHeld()
		}
	}
	freshReadReplaceWaitHook = func() {
		if waits.Add(1) == 1 {
			time.AfterFunc(3*projectedReadBudget, f.open)
		}
	}
	projectedReadWindowLatchHook = func(deadline time.Time) {
		mu.Lock()
		defer mu.Unlock()
		latched = append(latched, time.Now())
		windows = append(windows, deadline)
	}
	t.Cleanup(func() {
		freshReadReplaceProbe, freshReadReplaceWaitHook, projectedReadWindowLatchHook = nil, nil, nil
	})

	res := f.callers(t)
	require.NoError(t, holdErr)
	f.open()
	awaitGap(t, done, "the held re-index of main.go")
	assertNoFreshTornRead(t, res)
	require.False(t, res.IsError, "the replay waited out the re-index: %s", resultText(res))
	require.Equal(t, 2, probes, "the overlapped read is voided and replayed exactly once")
	require.GreaterOrEqual(t, waits.Load(), int32(1), "the replay found main.go's window open and waited")
	// The replay still reads under a projection window: one of its own,
	// started after the void and no longer than the projection budget.
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, windows, 2, "the first attempt and the replay each start one projection window")
	require.True(t, windows[1].After(windows[0]), "the replay's window is its own, not the voided attempt's")
	require.True(t, windows[1].After(latched[1]), "the replay's window is open when it starts")
	require.LessOrEqual(t, windows[1].Sub(latched[1]), projectedReadBudget,
		"the replay's window is bounded by the projection budget")
}

// Given a re-index of other.go held mid-replacement, when callers of
// main.go's Target are read fresh, then the read neither waits for nor is
// voided by the window over a file its answer does not depend on.
func TestFreshCallersIgnoreWindowsOverUnrelatedFiles(t *testing.T) {
	f := newFreshReplaceFixture(t)
	done, err := f.replaceFileHeld(f.other, "package main\n\nfunc Other() {}\n\nfunc More() {}\n")
	require.NoError(t, err)
	defer func() { f.open(); awaitGap(t, done, "the held re-index of other.go") }()
	var probes, waits int
	freshReadReplaceProbe = func() { probes++ }
	freshReadReplaceWaitHook = func() { waits++ }
	t.Cleanup(func() { freshReadReplaceProbe, freshReadReplaceWaitHook = nil, nil })

	res := f.callers(t)
	assertNoFreshTornRead(t, res)
	require.False(t, res.IsError, resultText(res))
	require.Contains(t, resultText(res), "main.go::Caller")
	require.Zero(t, waits, "a window over other.go does not delay the read")
	require.Equal(t, 1, probes, "a window over other.go does not void the read")
}

// Given a re-index of remote.go, a caller of Target in another file, held in
// its window, when callers of Target are read fresh, then the read waits:
// replacing a caller replaces its outgoing edges, so the window covers the
// endpoint's file, main.go. An edit leaves remote.go's old rows readable until
// they are replaced. A file that outgrew the size limit is evicted first.
func TestFreshCallersWaitForAReplacedCallerFile(t *testing.T) {
	const edited = "package main\n\nfunc Remote() { Target() }\n\nfunc Extra() { Target() }\n"
	for _, tc := range []struct {
		name, body string
		evicted    bool
	}{
		{"edited", edited, false},
		{"over the size limit", edited + strings.Repeat("// more\n", freshReplaceMaxFile/8), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFreshReplaceFixture(t)
			remote := filepath.Join(filepath.Dir(f.path), "remote.go")
			done, err := f.replaceFileHeld(remote, tc.body)
			require.NoError(t, err)
			require.Equal(t, tc.evicted, f.store.GetNode("remote.go::Remote") == nil, "precondition: only a skipped file has an evicted window")
			var waits int
			freshReadReplaceWaitHook = func() { waits++ }
			t.Cleanup(func() { freshReadReplaceWaitHook = nil })
			timer := time.AfterFunc(freshReplaceHoldFor, f.open)
			defer timer.Stop()

			res := f.callers(t)
			f.open()
			awaitGap(t, done, "the held re-index of remote.go")
			assertNoFreshTornRead(t, res)
			require.False(t, res.IsError, resultText(res))
			require.NotZero(t, waits, "the window over the caller covers Target's file")
			text := resultText(res)
			require.Contains(t, text, "main.go::Caller")
			if tc.evicted {
				require.NotContains(t, text, "remote.go::", "a skipped file has no calls")
				require.NotNil(t, f.store.GetNode("remote.go"), "the skipped file is recorded")
				return
			}
			require.Contains(t, text, "remote.go::Remote")
			assertOldNeverComplete(t, res, "remote.go::Extra")
		})
	}
}

// A window that stays open past the deadline answers typed and retriable.
func TestFreshReadReplaceWaitExpiresTyped(t *testing.T) {
	f := newFreshReplaceFixture(t)
	done, err := f.replaceHeld()
	require.NoError(t, err)
	defer func() { f.open(); awaitGap(t, done, "the held re-index of main.go") }()
	before := viewmetrics.Read()
	snapshot, pending, err := f.s.awaitQuietReplace(t.Context(), time.Now().Add(50*time.Millisecond), []string{"main.go"}, "")
	after := viewmetrics.Read()
	require.NoError(t, err)
	require.Nil(t, snapshot)
	require.NotNil(t, pending)
	require.EqualValues(t, 1, freshReplaceCounted(before, after, viewmetrics.FreshReadReplaceWaited), "the expired wait is counted once")
	require.EqualValues(t, 1, freshReplaceCounted(before, after, viewmetrics.FreshReadReplaceRefused))
	require.True(t, pending.IsError)
	require.Contains(t, resultText(pending), string(ErrCodeFileViewPending))
	require.Contains(t, resultText(pending), "reindex_in_flight")
}

func TestRetryFreshReadReplacedReplaysOnceThenRefuses(t *testing.T) {
	for _, overlaps := range []int{1, 2} {
		calls := 0
		handler := retryFreshReadReplaced(func(context.Context, mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
			calls++
			if calls <= overlaps {
				return nil, errFreshReadReplaced
			}
			return mcplib.NewToolResultText("whole"), nil
		})
		before := viewmetrics.Read()
		res, err := handler(t.Context(), mcplib.CallToolRequest{})
		after := viewmetrics.Read()
		require.NoError(t, err)
		require.EqualValues(t, 1, freshReplaceCounted(before, after, viewmetrics.FreshReadReplaceReplayed), "one replay either way")
		if overlaps == 1 {
			require.Equal(t, "whole", resultText(res))
			require.Equal(t, 2, calls)
			require.Zero(t, freshReplaceCounted(before, after, viewmetrics.FreshReadReplaceRefused))
			continue
		}
		require.True(t, res.IsError, "two overlaps refuse instead of answering torn")
		require.Contains(t, resultText(res), string(ErrCodeFileViewPending))
		require.Equal(t, 2, calls)
		require.EqualValues(t, 1, freshReplaceCounted(before, after, viewmetrics.FreshReadReplaceRefused))
	}
}

// freshReplaceCounted is how far FreshReadReplaceTotal{outcome} moved.
func freshReplaceCounted(before, after viewmetrics.Snapshot, outcome string) int64 {
	key := viewmetrics.FreshReadReplaceTotal + "{outcome=" + outcome + "}"
	return after.Counters[key] - before.Counters[key]
}
