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
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
)

// freshReplaceHoldFor ends a held window on its own, so a read that waits for
// the window answers after it and a failing test does not hang.
const freshReplaceHoldFor = time.Second

// quietTierWatcher is a watcher with no outstanding tickets: the tier wait
// before the handler finds nothing pending, as it does when a re-index runs
// with no watcher ticket or opens after the wait.
type quietTierWatcher struct{ mutationTestWatcher }

func (quietTierWatcher) TierPaths() map[string]indexer.MutationTierState { return nil }

// freshReplaceFixture is a SQLite-backed server over main.go, whose Caller
// calls Target, and a hook that holds main.go's re-index between its eviction
// and its re-add until open is called.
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
	f.idx = indexer.New(f.store, testRegistry(), config.Default().Index, zap.NewNop())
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
// background with no watcher ticket. It returns once the re-index holds
// main.go evicted, and a channel closed when the re-index finishes.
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
	res, err := externalVersionRegisteredCall(f.s, f.ctx, 7, "get_callers", map[string]any{
		"id": "main.go::Target", "format": "json", "max_bytes": 0, "require_fresh": true, "freshness_scope": "relations",
	})
	require.NoError(t, err)
	require.NotNil(t, res)
	return res
}

// assertNoFreshTornRead holds both invariants: a reader never sees the empty
// middle of a replacement, and an answer whose own label is pending or
// incomplete never claims fresh. A typed retriable refusal is allowed.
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
	for _, block := range []map[string]any{freshnessBlock(t, body["freshness"]), metaFreshness(res)} {
		if block["fresh"] != true {
			continue
		}
		require.NotContains(t, []any{"pending", "failed"}, block["graph_freshness"], "fresh beside a pending label: %s", text)
		require.NotEqual(t, false, block["complete"], "fresh beside complete:false: %s", text)
	}
}

func freshnessBlock(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	var block map[string]any
	if len(raw) > 0 {
		require.NoError(t, json.Unmarshal(raw, &block))
	}
	return block
}

func metaFreshness(res *mcplib.CallToolResult) map[string]any {
	if res.Meta == nil {
		return nil
	}
	block, _ := res.Meta.AdditionalFields["freshness"].(map[string]any)
	return block
}

// Given a re-index of main.go held between the eviction of its rows and their
// re-add, with no ticket pending at the tier wait, when callers of Target are
// read with require_fresh relations, then the answer is never the empty,
// fresh-marked middle: the read waits until the file is whole again.
func TestFreshCallersNeverServeHalfReplacedFile(t *testing.T) {
	f := newFreshReplaceFixture(t)
	done, err := f.replaceHeld()
	require.NoError(t, err)
	require.Nil(t, f.store.GetNode("main.go::Target"), "precondition: main.go is evicted while the re-index is held")
	timer := time.AfterFunc(freshReplaceHoldFor, f.open)
	defer timer.Stop()

	res := f.callers(t)
	f.open()
	awaitGap(t, done, "the held re-index of main.go")
	assertNoFreshTornRead(t, res)
	require.False(t, res.IsError, "the window ended within the wait: %s", resultText(res))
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

// Given a re-index of remote.go, a caller of Target in another file, held
// between eviction and re-add, when callers of Target are read fresh, then
// the read waits: evicting a caller deletes its outgoing edges, so the window
// covers the endpoint's file, main.go, and the answer keeps remote.go's call.
func TestFreshCallersWaitForAnEvictedCallerFile(t *testing.T) {
	f := newFreshReplaceFixture(t)
	remote := filepath.Join(filepath.Dir(f.path), "remote.go")
	done, err := f.replaceFileHeld(remote, "package main\n\nfunc Remote() { Target() }\n\nfunc Extra() {}\n")
	require.NoError(t, err)
	require.Nil(t, f.store.GetNode("remote.go::Remote"), "precondition: remote.go is evicted while the re-index is held")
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
	require.NotZero(t, waits, "the window over the evicted caller covers Target's file")
	require.Contains(t, resultText(res), "remote.go::Remote", "the evicted caller's call is not missing from the answer")
}

// A window that stays open past the deadline answers typed and retriable.
func TestFreshReadReplaceWaitExpiresTyped(t *testing.T) {
	f := newFreshReplaceFixture(t)
	done, err := f.replaceHeld()
	require.NoError(t, err)
	defer func() { f.open(); awaitGap(t, done, "the held re-index of main.go") }()
	snapshot, pending, err := f.s.awaitQuietReplace(t.Context(), time.Now().Add(50*time.Millisecond), []string{"main.go"})
	require.NoError(t, err)
	require.Nil(t, snapshot)
	require.NotNil(t, pending)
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
		res, err := handler(t.Context(), mcplib.CallToolRequest{})
		require.NoError(t, err)
		if overlaps == 1 {
			require.Equal(t, "whole", resultText(res))
			require.Equal(t, 2, calls)
			continue
		}
		require.True(t, res.IsError, "two overlaps refuse instead of answering torn")
		require.Contains(t, resultText(res), string(ErrCodeFileViewPending))
		require.Equal(t, 2, calls)
	}
}

func TestFreshClaimYieldsToPendingLabel(t *testing.T) {
	for name, label := range map[string]map[string]any{
		"pending":    {"graph_freshness": "pending"},
		"failed":     {"graph_freshness": "failed"},
		"incomplete": {"complete": false},
	} {
		t.Run(name, func(t *testing.T) {
			fields := map[string]any{"fresh": true, "waited_ms": int64(0)}
			reconcileFreshAgainst(fields, label)
			require.Equal(t, false, fields["fresh"])
			require.NotEmpty(t, fields["fresh_reason"])
		})
	}
	kept := map[string]any{"fresh": true, "graph_freshness": "unknown"}
	reconcileFreshClaim(kept)
	require.Equal(t, true, kept["fresh"], "a source view's unknown graph label is not a pending one")
	reason := map[string]any{"fresh": true, "fresh_reason": "route_withdrawn", "graph_freshness": "pending"}
	reconcileFreshClaim(reason)
	require.Equal(t, false, reason["fresh"])
	require.Equal(t, "route_withdrawn", reason["fresh_reason"], "an existing reason is kept")

	// The tier rider merged into a block that already claims fresh.
	res := decorateResultWithFreshness(mcplib.NewToolResultText(`{"edges":[],"freshness":{"fresh":true,"waited_ms":0}}`),
		map[string]any{"graph_freshness": "pending", "complete": false, "pending_files": []string{"main.go"}})
	body, err := sharedReceiptJSONBody(res)
	require.NoError(t, err)
	block := freshnessBlock(t, body["freshness"])
	require.Equal(t, false, block["fresh"])
	require.Equal(t, freshReasonGraphPending, block["fresh_reason"])

	// Meta: a fresh claim merged onto a pending label, and the reverse.
	meta := mergeFreshnessResultMeta(mergeFreshnessResultMeta(mcplib.NewToolResultText("x"), map[string]any{"graph_freshness": "pending"}), map[string]any{"fresh": true})
	require.Equal(t, false, metaFreshness(meta)["fresh"])

	// The view rider's claim is checked against every channel's label.
	gcx := answerFreshnessLabel(nil, "GCX1 tool=get_callers graph_freshness=pending\nrows", nil)
	require.Equal(t, "pending", gcx["graph_freshness"])
	line := answerFreshnessLabel(nil, "relations: pending (1 files)\nbody", nil)
	require.Equal(t, "pending", line["graph_freshness"])
}
