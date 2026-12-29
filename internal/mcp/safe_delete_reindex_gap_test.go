//go:build !gortex_mcp_sharded || gortex_mcp_shard2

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

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

// reindexGapFixture is an indexed repository (or two) whose b.go holds the
// only call to Target, with a hook that holds b.go's re-index between its
// eviction and its re-add until open is called.
type reindexGapFixture struct {
	s          *Server
	idx        *indexer.Indexer // the indexer that owns b.go
	a, b       string
	target     string
	callerBody string
	entered    chan struct{}
	release    chan struct{}
	opened     sync.Once
	stuck      chan struct{} // closed when a delete blocked behind a held re-index
	stuckOnce  sync.Once
	saves      atomic.Int32
}

func (f *reindexGapFixture) open() { f.opened.Do(func() { close(f.release) }) }

func newReindexGapFixture(t *testing.T) *reindexGapFixture {
	t.Helper()
	dir := t.TempDir()
	f := &reindexGapFixture{a: filepath.Join(dir, "a.go"), b: filepath.Join(dir, "b.go"), target: "a.go::Target",
		callerBody: "package a\n\nfunc Caller() int { return Target() }\n"}
	writeGapFile(t, filepath.Join(dir, "go.mod"), "module example.com/a\n\ngo 1.22\n")
	writeGapFile(t, f.a, "package a\n\nfunc Target() int { return 1 }\n")
	writeGapFile(t, f.b, f.callerBody)
	g := graph.New()
	f.idx = indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
	_, err := f.idx.Index(dir)
	require.NoError(t, err)
	f.s = &Server{indexer: f.idx, graph: g, session: newSessionState(), tokenStats: &tokenStats{},
		symHistory: &symbolHistory{entries: make(map[string][]SymbolModification)}, sessions: newSessionMap(), toolScopes: newScopeRegistry()}
	f.hold(t)
	return f
}

// newCrossRepoReindexGapFixture is the daemon's shape: two repositories in
// one multi-repository indexer, where repo-b's b.go holds the only call to
// repo-a's Target.
func newCrossRepoReindexGapFixture(t *testing.T) *reindexGapFixture {
	t.Helper()
	root := t.TempDir()
	repoA, repoB := filepath.Join(root, "repo-a"), filepath.Join(root, "repo-b")
	f := &reindexGapFixture{a: filepath.Join(repoA, "a.go"), b: filepath.Join(repoB, "b.go"), target: "repo-a/a.go::Target",
		callerBody: "package b\n\nimport \"example.com/a\"\n\nfunc Caller() int { return a.Target() }\n"}
	require.NoError(t, os.MkdirAll(repoA, 0o755))
	require.NoError(t, os.MkdirAll(repoB, 0o755))
	writeGapFile(t, filepath.Join(repoA, "go.mod"), "module example.com/a\n\ngo 1.22\n")
	writeGapFile(t, f.a, "package a\n\nfunc Target() int { return 1 }\n")
	writeGapFile(t, filepath.Join(repoB, "go.mod"), "module example.com/b\n\ngo 1.22\n")
	writeGapFile(t, f.b, f.callerBody)

	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	// One workspace, so repo-b's import of example.com/a binds to repo-a.
	gc := &config.GlobalConfig{Repos: []config.RepoEntry{
		{Path: repoA, Name: "repo-a", Workspace: "shared"}, {Path: repoB, Name: "repo-b", Workspace: "shared"}}}
	gc.SetConfigPath(cfgPath)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(cfgPath)
	require.NoError(t, err)
	g := graph.New()
	mi := indexer.NewMultiIndexer(g, testRegistry(), search.NewNull(), cm, zap.NewNop())
	for _, entry := range cm.Global().ReposSnapshot() {
		_, err := mi.TrackRepoCtx(context.Background(), entry)
		require.NoError(t, err)
	}
	f.idx = mi.GetIndexer("repo-b")
	require.NotNil(t, f.idx)
	f.s = &Server{multiIndexer: mi, graph: g, session: newSessionState(), tokenStats: &tokenStats{},
		symHistory: &symbolHistory{entries: make(map[string][]SymbolModification)}, sessions: newSessionMap(), toolScopes: newScopeRegistry()}
	f.hold(t)
	return f
}

func (f *reindexGapFixture) hold(t *testing.T) {
	f.entered, f.release, f.stuck = make(chan struct{}, 1), make(chan struct{}), make(chan struct{})
	t.Cleanup(indexer.SetStructuralReplaceHookForTest(func(writer string, paths []string) {
		if (writer == "indexFile" || writer == "structuralBatch") && slices.ContainsFunc(paths, func(p string) bool { return strings.HasSuffix(p, "b.go") }) {
			select {
			case f.entered <- struct{}{}:
			default:
			}
			<-f.release
		}
	}))
	t.Cleanup(f.open)
}

// saveCaller is an external save of b.go (one more function; the call to
// Target stays), re-indexed in the background with no MCP receipt. It returns
// once the re-index is held in b.go's window, and a channel closed when it finishes.
func (f *reindexGapFixture) saveCaller(t *testing.T) <-chan struct{} {
	t.Helper()
	n := f.saves.Add(1)
	writeGapFile(t, f.b, f.callerBody+"\nfunc Extra"+strings.Repeat("X", int(n))+"() {}\n")
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = f.idx.IndexFile(f.b)
	}()
	select {
	case <-f.entered:
	case <-time.After(reindexGapBound):
		t.Fatal("the re-index of b.go never reached its window")
	}
	return done
}

// delete calls safe_delete_symbol on Target. A delete that writes inside a
// held window then waits on its own re-index, which queues behind the held
// one; the fixture opens the window after reindexGapBound so the test fails
// instead of hanging.
func (f *reindexGapFixture) delete(t *testing.T, dryRun bool) map[string]any {
	t.Helper()
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"id": f.target, "dry_run": dryRun}
	type reply struct {
		res *mcp.CallToolResult
		err error
	}
	replies := make(chan reply, 1)
	go func() {
		res, err := f.s.handleSafeDeleteSymbol(t.Context(), req)
		replies <- reply{res, err}
	}()
	var r reply
	select {
	case r = <-replies:
	case <-time.After(reindexGapBound):
		onDisk := f.targetOnDisk(t)
		f.open()
		f.stuckOnce.Do(func() { close(f.stuck) })
		r = <-replies
		t.Fatalf("delete blocked behind the held re-index (Target still on disk: %v, reply: %+v)", onDisk, r.res)
	}
	require.NoError(t, r.err)
	require.NotNil(t, r.res)
	text, ok := r.res.Content[0].(mcp.TextContent)
	require.True(t, ok)
	var body map[string]any
	require.NoError(t, json.Unmarshal([]byte(text.Text), &body), text.Text)
	body["is_error"] = r.res.IsError
	return body
}

func (f *reindexGapFixture) targetOnDisk(t *testing.T) bool {
	t.Helper()
	raw, err := os.ReadFile(f.a)
	require.NoError(t, err)
	return strings.Contains(string(raw), "func Target(")
}

// Given an external save whose re-index of b.go, the only caller file, is held
// in its replace window, when Target is deleted for real, then
// nothing is deleted and the answer is a typed retriable refusal; a dry run in
// the same window still answers its preview. After the window the delete
// sees the reference. The cross-repository case is the daemon's shape, where
// the caller's indexer is not the target's.
func TestSafeDeleteDoesNotDeleteOnAReadInsideACallerReindex(t *testing.T) {
	for name, newFixture := range map[string]func(*testing.T) *reindexGapFixture{
		"single repository": newReindexGapFixture,
		"cross repository":  newCrossRepoReindexGapFixture,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			require.Equal(t, "rejected_has_references", f.delete(t, false)["status"],
				"the fixture's call must count as a reference")
			done := f.saveCaller(t)

			assert.Equal(t, "preview", f.delete(t, true)["status"])
			out := f.delete(t, false)
			assert.True(t, f.targetOnDisk(t), "nothing was deleted: %v", out)
			assert.Equal(t, true, out["is_error"])
			assert.Equal(t, string(ErrCodeFileViewPending), out["error_code"])
			assert.Equal(t, true, out["retriable"])
			assert.Equal(t, map[string]any{"reason": "reindex_in_flight", "retry_scope": "read_only", "delivery_unknown": false}, out["data"])

			f.open()
			awaitGap(t, done, "the re-index of b.go")
			assert.Equal(t, "rejected_has_references", f.delete(t, false)["status"])
			assert.True(t, f.targetOnDisk(t))
		})
	}
}

// nodeSpy runs before on each node read of one symbol.
type nodeSpy struct {
	graph.Store
	id     string
	before func()
}

func (s nodeSpy) GetNode(id string) *graph.Node {
	if id == s.id {
		s.before()
	}
	return s.Store.GetNode(id)
}

// Given a delete whose first reads land inside b.go's held re-index, so they
// count no reference, when the delete waits and the re-index ends, then its
// decisive reads under the path lock count the reference again and it writes
// nothing. When a second re-index of b.go starts right after that wait, so
// the decisive reads also count no reference, then the delete refuses with a
// retriable error instead of acting on them.
func TestSafeDeleteWaitsOutAReindexAndRefusesOneDuringItsReads(t *testing.T) {
	for _, secondReindex := range []bool{false, true} {
		name := map[bool]string{false: "re-index ends during the wait", true: "re-index during the decisive reads"}[secondReindex]
		t.Run(name, func(t *testing.T) {
			f := newReindexGapFixture(t)
			done := f.saveCaller(t)
			waited := false
			safeDeleteReindexWaitHook = func() {
				waited = true
				f.open()
			}
			t.Cleanup(func() { safeDeleteReindexWaitHook = nil })
			// The decisive reads start by reading Target's node again. The
			// hook runs on the delete's goroutine, so it records failures
			// instead of failing the test there.
			var second chan error
			proceed := make(chan struct{})
			var hookErr error
			f.s.graph = nodeSpy{Store: f.s.graph, id: f.target, before: func() {
				if !secondReindex || !waited || second != nil {
					return
				}
				second = make(chan error, 1)
				select {
				case <-done:
				case <-time.After(reindexGapBound):
					hookErr = errors.New("the first re-index of b.go did not finish")
					return
				}
				entered := make(chan struct{})
				indexer.SetStructuralReplaceHookForTest(func(writer string, paths []string) {
					if (writer == "indexFile" || writer == "structuralBatch") && slices.ContainsFunc(paths, func(p string) bool { return strings.HasSuffix(p, "b.go") }) {
						close(entered)
						select {
						case <-proceed:
						case <-f.stuck: // a failing delete blocked behind this window
						}
					}
				})
				if hookErr = os.WriteFile(f.b, []byte(f.callerBody+"\nfunc Second() {}\n"), 0o644); hookErr != nil {
					return
				}
				go func() { second <- f.idx.IndexFile(f.b) }()
				select {
				case <-entered:
				case <-time.After(reindexGapBound):
					hookErr = errors.New("the second re-index never reached its window")
				}
			}}
			out := f.delete(t, false)
			close(proceed)
			require.NoError(t, hookErr)
			assert.True(t, waited, "the delete waited on the first re-index")
			assert.True(t, f.targetOnDisk(t), "nothing was deleted: %v", out)
			if secondReindex {
				require.NotNil(t, second)
				assert.Equal(t, map[string]any{"reason": "reindex_in_flight", "retry_scope": "read_only", "delivery_unknown": false}, out["data"], out)
				select {
				case err := <-second:
					require.NoError(t, err)
				case <-time.After(reindexGapBound):
					t.Fatal("the second re-index did not finish")
				}
			} else {
				assert.Equal(t, "source_authority_changed", out["status"], out)
			}
			awaitGap(t, done, "the re-index of b.go")
		})
	}
}

// holdWriter installs a hook that stops the given re-index writer at its hook
// point when its paths match, until release is closed (or a failing delete
// blocked behind it), and returns a channel closed when it got there.
func (f *reindexGapFixture) holdWriter(t *testing.T, writer, suffix string, release <-chan struct{}) <-chan struct{} {
	t.Helper()
	entered := make(chan struct{})
	var once sync.Once
	t.Cleanup(indexer.SetStructuralReplaceHookForTest(func(w string, paths []string) {
		if w == writer && slices.ContainsFunc(paths, func(p string) bool { return strings.HasSuffix(p, suffix) }) {
			once.Do(func() { close(entered) })
			select {
			case <-release:
			case <-f.stuck:
			}
		}
	}))
	return entered
}

// Given a batch that changes Target's signature (the call still compiles),
// held after it re-added a.go (or later, in its deferred resolver catch-up)
// with b.go's call parked on a placeholder (in the cross-repository case the
// Go module one, unresolved::extern::example.com/a::Target), when Target is
// deleted for real, then the delete refuses with a retriable error naming the
// parked call and deletes nothing. Once resolution binds the call again the
// delete sees it as a reference.
func TestSafeDeleteRefusesWhileACallerIsParkedForRebind(t *testing.T) {
	for _, tc := range []struct {
		name       string
		newFixture func(*testing.T) *reindexGapFixture
		writer     string
		restart    bool // the in-memory ledger is lost; the edge stash remains
	}{
		{"single repository", newReindexGapFixture, "structuralBatchAdded", false},
		{"cross repository", newCrossRepoReindexGapFixture, "structuralBatchAdded", false},
		{"single repository, deferred catch-up", newReindexGapFixture, "resolverCatchup", false},
		{"cross repository, deferred catch-up", newCrossRepoReindexGapFixture, "resolverCatchup", false},
		{"single repository, after a restart", newReindexGapFixture, "resolverCatchup", true},
		{"cross repository, after a restart", newCrossRepoReindexGapFixture, "resolverCatchup", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.newFixture(t)
			owner := f.s.indexer
			if f.s.multiIndexer != nil {
				owner = f.s.multiIndexer.GetIndexer("repo-a")
			}
			release := make(chan struct{})
			entered := f.holdWriter(t, tc.writer, "a.go", release)
			t.Cleanup(func() { releaseOnce(release) })
			writeGapFile(t, f.a, "package a\n\nfunc Target(xs ...int) int { return len(xs) }\n")
			done := make(chan error, 1)
			go func() {
				_, err := owner.IncrementalReindexPaths(filepath.Dir(f.a), []string{f.a})
				done <- err
			}()
			awaitGap(t, entered, "the batch re-adding a.go")
			if tc.restart {
				indexer.ForgetParkedReferencesForTest(f.s.graph)
			}

			out := f.delete(t, false)
			releaseOnce(release)
			assert.True(t, f.targetOnDisk(t), "nothing was deleted: %v", out)
			assert.Equal(t, true, out["retriable"], out)
			data, _ := out["data"].(map[string]any)
			require.NotNil(t, data, out)
			assert.Equal(t, "references_pending_rebind", data["reason"])
			assert.EqualValues(t, 1, data["parked_count"])
			parked, _ := data["parked"].([]any)
			require.Len(t, parked, 1)
			assert.True(t, strings.HasSuffix(parked[0].(map[string]any)["file_path"].(string), "b.go"), parked)
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(reindexGapBound):
				t.Fatal("the batch did not finish")
			}
			assert.Empty(t, indexer.ParkedReferences(f.s.graph, f.target), "resolution bound the call again")
			target := f.s.graph.GetNode(f.target)
			require.NotNil(t, target)
			assert.Empty(t, indexer.PersistedParkedReferences(f.s.graph, target, f.s.multiIndexer.GoModulePath(target.RepoPrefix)), "resolution dropped the stash")
			assert.Equal(t, "rejected_has_references", f.delete(t, false)["status"])
		})
	}
}

// Given an unrelated Python call x.Close() on a receiver the graph cannot
// type, which stays on unresolved::*.Close for good, when an unused T.Close is deleted with
// no re-index in flight, then it is deleted: an unresolved call that merely
// shares the name does not block it.
func TestSafeDeleteIgnoresAnUnrelatedSameNameUnresolvedCall(t *testing.T) {
	dir := t.TempDir()
	writeGapFile(t, filepath.Join(dir, "go.mod"), "module example.com/a\n\ngo 1.22\n")
	writeGapFile(t, filepath.Join(dir, "a.go"), "package a\n\ntype T struct{}\n\nfunc (T) Close() error { return nil }\n")
	writeGapFile(t, filepath.Join(dir, "b.py"), "def use(x):\n    x.Close()\n")
	g := graph.New()
	idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)
	var parkedOnName int
	for _, id := range graph.UnresolvedNameCandidateIDsForName("Close", "") {
		parkedOnName += len(g.GetInEdges(id))
	}
	require.Positive(t, parkedOnName, "the fixture needs an unresolved same-name call")
	s := &Server{indexer: idx, graph: g, session: newSessionState(), tokenStats: &tokenStats{},
		symHistory: &symbolHistory{entries: make(map[string][]SymbolModification)}, sessions: newSessionMap(), toolScopes: newScopeRegistry()}
	out := callSafeDelete(t, s, map[string]any{"id": "a.go::T.Close", "dry_run": false})
	assert.Equal(t, "deleted", out["status"], out)
}

// Given the daemon's multi-repository indexer re-indexing all of repo-b, the
// repository holding the only call to repo-a's Target, when the re-index has
// evicted repo-b and not yet rebuilt it, then a real delete of Target refuses
// at once, naming repo-b, without waiting, and deletes nothing; once the
// re-index finishes the delete sees the reference.
func TestSafeDeleteRefusesDuringAWholeRepositoryReindex(t *testing.T) {
	f := newCrossRepoReindexGapFixture(t)
	release := make(chan struct{})
	entered := f.holdWriter(t, "repository", "repo-b", release)
	t.Cleanup(func() { releaseOnce(release) })
	waited := false
	safeDeleteReindexWaitHook = func() { waited = true }
	t.Cleanup(func() { safeDeleteReindexWaitHook = nil })
	done := make(chan error, 1)
	go func() {
		_, err := f.s.multiIndexer.IndexRepo("repo-b")
		done <- err
	}()
	awaitGap(t, entered, "the repository re-index evicting repo-b")

	out := f.delete(t, false)
	assert.True(t, f.targetOnDisk(t), "nothing was deleted: %v", out)
	assert.False(t, waited, "a repository re-index refuses without waiting")
	assert.Equal(t, map[string]any{"reason": "reindex_in_flight", "repositories": []any{"repo-b"}, "retry_scope": "read_only", "delivery_unknown": false}, out["data"], out)
	releaseOnce(release)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(reindexGapBound):
		t.Fatal("the repository re-index did not finish")
	}
	assert.Equal(t, "rejected_has_references", f.delete(t, false)["status"])
}

func TestRenameMoveAndInlineRefuseDuringAWholeRepositoryReindex(t *testing.T) {
	f := newCrossRepoReindexGapFixture(t)
	f.s.engine = query.NewEngine(f.s.graph)
	release := make(chan struct{})
	entered := f.holdWriter(t, "repository", "repo-b", release)
	t.Cleanup(func() { releaseOnce(release) })
	done := make(chan error, 1)
	go func() {
		_, err := f.s.multiIndexer.IndexRepo("repo-b")
		done <- err
	}()
	awaitGap(t, entered, "the repository re-index evicting repo-b")

	moved := filepath.Join(filepath.Dir(f.a), "sub", "moved.go")
	run := func(handler func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error), args map[string]any) map[string]any {
		t.Helper()
		req := mcp.CallToolRequest{}
		req.Params.Arguments = args
		type reply struct {
			res *mcp.CallToolResult
			err error
		}
		replies := make(chan reply, 1)
		go func() {
			res, err := handler(t.Context(), req)
			replies <- reply{res, err}
		}()
		select {
		case r := <-replies:
			require.NoError(t, r.err)
			text, ok := singleTextContent(r.res)
			require.True(t, ok)
			var body map[string]any
			require.NoError(t, json.Unmarshal([]byte(text), &body), text)
			return body
		case <-time.After(reindexGapBound):
			f.stuckOnce.Do(func() { close(f.stuck) })
			<-replies
			t.Fatalf("%v blocked behind the held re-index", args)
			return nil
		}
	}
	rename := map[string]any{"id": f.target, "new_name": "Renamed"}
	for name, out := range map[string]map[string]any{
		"rename": run(f.s.handleRenameSymbol, rename),
		"move":   run(f.s.handleMoveSymbol, map[string]any{"id": f.target, "target_file": moved, "target_package": "sub"}),
		"inline": run(f.s.handleInlineSymbol, map[string]any{"id": f.target}),
	} {
		data, _ := out["data"].(map[string]any)
		assert.Equal(t, "reindex_in_flight", data["reason"], "%s: %v", name, out)
		assert.Equal(t, []any{"repo-b"}, data["repositories"], name)
	}
	assert.True(t, f.targetOnDisk(t), "no file changed")
	assert.NoFileExists(t, moved)

	releaseOnce(release)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(reindexGapBound):
		t.Fatal("the repository re-index did not finish")
	}
	assert.Equal(t, "applied", run(f.s.handleRenameSymbol, rename)["status"])
	for path, want := range map[string]string{f.a: "func Renamed()", f.b: "a.Renamed()"} {
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Contains(t, string(raw), want, path)
	}
}

func TestRenameMoveAndInlineRefuseWhileACallerIsParkedForRebind(t *testing.T) {
	for _, tc := range []struct {
		name       string
		newFixture func(*testing.T) *reindexGapFixture
		restart    bool
	}{
		{"single repository", newReindexGapFixture, false},
		{"cross repository", newCrossRepoReindexGapFixture, false},
		{"single repository, after a restart", newReindexGapFixture, true},
		{"cross repository, after a restart", newCrossRepoReindexGapFixture, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.newFixture(t)
			f.s.engine = query.NewEngine(f.s.graph)
			owner := f.s.indexer
			if f.s.multiIndexer != nil {
				owner = f.s.multiIndexer.GetIndexer("repo-a")
			}
			release := make(chan struct{})
			entered := f.holdWriter(t, "resolverCatchup", "a.go", release)
			t.Cleanup(func() { releaseOnce(release) })
			writeGapFile(t, f.a, "package a\n\nfunc Target() any { return 1 }\n")
			done := make(chan error, 1)
			go func() {
				_, err := owner.IncrementalReindexPaths(filepath.Dir(f.a), []string{f.a})
				done <- err
			}()
			awaitGap(t, entered, "the deferred catch-up of a.go")
			if tc.restart {
				indexer.ForgetParkedReferencesForTest(f.s.graph)
			}

			moved := filepath.Join(filepath.Dir(f.a), "sub", "moved.go")
			for name, call := range map[string]struct {
				handler func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error)
				args    map[string]any
			}{
				"rename": {f.s.handleRenameSymbol, map[string]any{"id": f.target, "new_name": "Renamed"}},
				"move":   {f.s.handleMoveSymbol, map[string]any{"id": f.target, "target_file": moved, "target_package": "sub"}},
				"inline": {f.s.handleInlineSymbol, map[string]any{"id": f.target}},
			} {
				text := f.call(t, call.handler, call.args)
				assert.Contains(t, text, `"error_code":"file_view_pending"`, name)
				assert.Contains(t, text, `"reason":"references_pending_rebind"`, name)
				assert.Contains(t, text, `"parked_count":1`, name)
			}
			assert.True(t, f.targetOnDisk(t), "no file changed")
			assert.NoFileExists(t, moved)
			raw, err := os.ReadFile(f.b)
			require.NoError(t, err)
			assert.Equal(t, f.callerBody, string(raw))

			releaseOnce(release)
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(reindexGapBound):
				t.Fatal("the batch did not finish")
			}
		})
	}
}
