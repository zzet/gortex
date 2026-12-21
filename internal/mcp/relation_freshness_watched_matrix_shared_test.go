package mcp

import (
	"context"
	"encoding/json"
	"fmt"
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
	toon "github.com/toon-format/toon-go"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
)

// watchedMatrixHold names the real publication step a fixture pauses in.
type watchedMatrixHold int

const (
	// Before the watcher evicts the file's old rows: the pre-change graph
	// stays queryable while the file on disk already changed.
	holdBeforeEviction watchedMatrixHold = iota
	// After the file's new rows and mtime are written, before the resolver
	// binds its calls: a new caller edge is still unresolved.
	holdAfterApply
)

type watchedMatrixStore struct {
	*store_sqlite.Store
	hold    watchedMatrixHold
	path    string
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (s *watchedMatrixStore) pause() {
	close(s.entered)
	<-s.release
}

func (s *watchedMatrixStore) EvictFiles(paths []string) (int, int) {
	if s.hold == holdBeforeEviction && slices.Contains(paths, s.path) && s.armed.CompareAndSwap(true, false) {
		s.pause()
	}
	return s.Store.EvictFiles(paths)
}

func (s *watchedMatrixStore) BulkSetFileMtimes(repo string, mtimes map[string]int64) error {
	if err := s.Store.BulkSetFileMtimes(repo, mtimes); err != nil {
		return err
	}
	if _, ok := mtimes[s.path]; ok && s.hold == holdAfterApply && s.armed.CompareAndSwap(true, false) {
		s.pause()
	}
	return nil
}

// watchedMatrixFixture is one indexed repository with a live watcher whose
// publication of a single file can be held, and one registered client
// session on either the facade surface or the full legacy tool surface.
type watchedMatrixFixture struct {
	s         *Server
	store     *watchedMatrixStore
	watcher   *indexer.Watcher
	relations *relationGenerationWitness
	ctx       context.Context
	path      string
	file      string
	facade    bool
	unblock   func()
}

func newWatchedMatrixFixture(t *testing.T, files map[string]string, file string, hold watchedMatrixHold, facade bool) *watchedMatrixFixture {
	t.Helper()
	selectedProjectionRegistry(t)
	t.Setenv("GORTEX_WATCHER_STARTUP_BARRIER_TIMEOUT", "30s")
	t.Setenv("GORTEX_QUERY_LOG", filepath.Join(t.TempDir(), "query-log.jsonl"))
	t.Setenv(batchTransactionDirEnv, filepath.Join(t.TempDir(), "transactions"))
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	for name, content := range files {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(content), 0o600))
	}
	sql, err := store_sqlite.Open(filepath.Join(t.TempDir(), "watched-matrix.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sql.Close()) })
	store := &watchedMatrixStore{Store: sql, hold: hold, path: file, entered: make(chan struct{}), release: make(chan struct{})}
	f := &watchedMatrixFixture{store: store, path: filepath.Join(root, file), file: file, facade: facade,
		unblock: sync.OnceFunc(func() { close(store.release) })}
	logger := zap.NewNop()
	idx := indexer.New(store, testRegistry(), config.Default().Index, logger)
	t.Cleanup(idx.Close)
	_, err = idx.Index(root)
	require.NoError(t, err)
	f.s = NewServer(query.NewEngine(store), store, idx, nil, logger, nil)
	t.Cleanup(func() { f.s.DrainBackground(); f.s.queryLog.Close() })
	f.s.editAckMode = config.EditAckLocal
	// A background poller can consume the hold without admitting a watcher generation.
	f.watcher, err = indexer.NewWatcher(idx, config.WatchConfig{Enabled: false, DebounceMs: 5}, logger)
	require.NoError(t, err)
	require.NoError(t, f.watcher.Start([]string{root}))
	t.Cleanup(func() { f.unblock(); require.NoError(t, f.watcher.Stop()) })
	require.Empty(t, f.watcher.DegradedReason())
	f.relations = newRelationGenerationWitness(f.path)
	f.s.SetWatcher(&sharedReceiptWatcher{Watcher: f.watcher, relations: f.relations})

	session := "watched-matrix-" + strings.NewReplacer("/", "-", " ", "-").Replace(t.Name())
	require.NoError(t, f.s.ConnectSession(session, func([]byte) error { return nil }))
	t.Cleanup(func() { f.s.DisconnectSession(session) })
	if facade {
		f.s.NoteSessionToolPolicy(session, FacadeSurfaceVersion, "hide")
	} else {
		f.s.NoteSessionToolPolicy(session, "all", "defer")
	}
	ctx, cancel := context.WithTimeout(f.s.WithClientSession(WithSessionID(t.Context(), session), session), 2*time.Minute)
	t.Cleanup(cancel)
	f.ctx = ctx
	require.NotNil(t, f.s.MCPServer().HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"watched-matrix","version":"1"}}}`)))
	return f
}

// edit applies one local-ACK tool edit and returns the edit's own watcher
// ticket and publication receipt. The facade session writes through the
// facade edit tool; the legacy session through edit_file.
func (f *watchedMatrixFixture) edit(t *testing.T, id int, args map[string]any) (*indexer.MutationTicket, *mutationReceipt) {
	t.Helper()
	tool := "edit_file"
	if f.facade {
		tool = "edit"
	}
	offer := &sharedReceiptOffer{ticket: make(chan *indexer.MutationTicket, 1)}
	editCtx := context.WithValue(f.ctx, sharedReceiptOfferKey{}, offer)
	f.store.armed.Store(true)
	ack, err := sharedReceiptJSON(f.s, editCtx, id, tool, args)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(ack["mutation_receipt"], &offer.receipt))
	require.NotEmpty(t, offer.receipt)
	require.JSONEq(t, `"local"`, string(ack["ack_mode"]))
	return sharedReceiptFreshContractPublication(t, editCtx, &sharedReceiptFixture{server: f.s}, offer)
}

const watchedMatrixHoldTimeout = time.Minute

func (f *watchedMatrixFixture) awaitHold(t *testing.T) {
	t.Helper()
	require.NoError(t, f.waitForHold(watchedMatrixHoldTimeout))
}

func (f *watchedMatrixFixture) waitForHold(timeout time.Duration) error {
	start := time.Now()
	select {
	case <-f.store.entered:
		return nil
	case <-f.ctx.Done():
		return fmt.Errorf("waiting for watched publication for %q: %w", f.file, f.ctx.Err())
	case <-time.After(timeout):
		return fmt.Errorf("watched publication for %q did not reach its real pause after %s", f.file, time.Since(start))
	}
}

func TestWatchedMatrixHoldDeadline(t *testing.T) {
	f := newWatchedMatrixFixture(t, map[string]string{
		"caller.go": "package main\nfunc Caller() {}\n",
	}, "caller.go", holdBeforeEviction, false)
	deadline, ok := f.ctx.Deadline()
	require.True(t, ok)
	require.Greater(t, time.Until(deadline), watchedMatrixHoldTimeout)

	// With no publication, either the hold timer or cancellation must end the wait.
	require.ErrorContains(t, f.waitForHold(time.Millisecond), f.file)
	canceled := *f
	ctx, cancel := context.WithCancel(f.ctx)
	canceled.ctx = ctx
	cancel()
	require.ErrorIs(t, canceled.waitForHold(time.Second), context.Canceled)

	// A subsequent native write must reach the hold with an admitted generation.
	f.store.armed.Store(true)
	require.NoError(t, os.WriteFile(f.path, []byte("package main\nfunc Changed() {}\n"), 0o600))
	f.awaitHold(t)
	require.NotZero(t, f.watcher.TierState(f.path).Generation)
	f.release(t, nil)
}

// release lets the held publication finish and waits for its receipt.
func (f *watchedMatrixFixture) release(t *testing.T, receipt *mutationReceipt) {
	t.Helper()
	f.unblock()
	if receipt != nil {
		select {
		case <-receipt.done:
		case <-f.ctx.Done():
			t.Fatal("original watched receipt did not finish after release")
		}
	}
	f.awaitNoGeneration(t)
}

func (f *watchedMatrixFixture) awaitNoGeneration(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool { return f.watcher.TierState(f.path).Generation == 0 },
		5*time.Second, 5*time.Millisecond, "the watcher kept an admitted generation for the file")
}

// recovered reads once the watcher has no admitted generation left for the
// file, until a reply carries no relation state. read scores the reply's edge
// set itself and returns its relation state. A read just after publication can
// still see a new generation for the same bytes: the edit's projection is
// retired only after its receipt completes, so the read can re-verify it and
// admit a catch-up, and FSEvents can deliver the edit's own native event after
// the edit's ticket has finished. The reply then truthfully reports that
// generation as pending. A reply may therefore carry a relation state only
// when the server's own freshness snapshots for that read saw a generation
// admitted during it, and the next reply after that generation publishes is
// scored again.
func (f *watchedMatrixFixture) recovered(t *testing.T, read func(id int) string) {
	t.Helper()
	for attempt := range 3 {
		f.awaitNoGeneration(t)
		admitted := f.relations.generation()
		state := read(10 + attempt)
		if state == "" {
			return
		}
		require.Greater(t, f.relations.generation(), admitted,
			"a reply after publication kept a relation state no generation admitted during its read explains: %s", state)
	}
	t.Fatal("replies after publication kept admitting catch-up generations")
}

// call issues one registered read in the session and decodes its body in the
// requested format. state is the TOON label line, or the JSON
// graph_freshness value; fields holds the JSON freshness fields. While a
// publication is held, the read can return the typed retriable projection
// refusal instead of data; that refusal shows no relation rows, so it cannot
// be silent stale. A held read retries it until the reply carries data, so
// every held phase still scores a real edge set. Any other refusal, and any
// refusal outside the held phase, fails the test.
func (f *watchedMatrixFixture) call(t *testing.T, id int, tool string, args map[string]any, asTOON, held bool) (payload map[string]any, state string, fields map[string]any) {
	t.Helper()
	var result *mcplib.CallToolResult
	for attempt := 1; ; attempt++ {
		var err error
		result, err = externalVersionRegisteredCall(f.s, f.ctx, id, tool, args)
		require.NoError(t, err)
		if !result.IsError {
			break
		}
		text := resultText(result)
		require.True(t, held, "only a held read may refuse: %s", text)
		require.Contains(t, text, projectionSuperseded.Error(), "unexpected refusal")
		if label, _, ok := strings.Cut(text, "\n"); ok && strings.HasPrefix(label, "relations: ") {
			require.Regexp(t, `^relations: pending \([0-9]+ files\)$`, label)
		}
		require.Less(t, attempt, 50, "held read kept refusing")
		time.Sleep(10 * time.Millisecond)
	}
	if asTOON {
		require.Nil(t, result.StructuredContent, "only the requested TOON text is evidence")
		body, ok := singleTextContent(result)
		require.True(t, ok)
		if strings.HasPrefix(body, "relations: ") {
			state, body, ok = strings.Cut(body, "\n")
			require.True(t, ok)
		}
		require.False(t, json.Valid([]byte(body)), "requested TOON returned JSON")
		decoded, err := toon.Decode([]byte(body), toon.WithStrictMode(true))
		require.NoError(t, err)
		payload, ok = decoded.(map[string]any)
		require.True(t, ok)
	} else {
		body, ok := singleTextContent(result)
		require.True(t, ok)
		require.NoError(t, json.Unmarshal([]byte(body), &payload))
	}
	require.Equal(t, false, payload["truncated"])
	rider, _ := payload["freshness"].(map[string]any)
	fields = rider
	if fields["graph_freshness"] == nil {
		fields = payload
	}
	if !asTOON {
		state, _ = fields["graph_freshness"].(string)
	}
	watchedMatrixNoFreshClaim(t, result, payload, rider, state)
	return payload, state, fields
}

// watchedMatrixNoFreshClaim checks that a reply disclosing pending relations
// does not also claim fresh data in its body, rider or metadata.
func watchedMatrixNoFreshClaim(t *testing.T, result *mcplib.CallToolResult, payload, rider map[string]any, state string) {
	t.Helper()
	if state == "" {
		return
	}
	var meta map[string]any
	if result.Meta != nil {
		meta, _ = result.Meta.AdditionalFields["freshness"].(map[string]any)
	}
	for _, claims := range []map[string]any{payload, rider, meta} {
		require.NotEqual(t, "fresh", claims["graph_freshness"])
		require.NotEqual(t, true, claims["fresh"])
	}
}

// requirePending checks the in-band pending disclosure for the held file.
func (f *watchedMatrixFixture) requirePending(t *testing.T, asTOON bool, state string, fields map[string]any) {
	t.Helper()
	if asTOON {
		require.Equal(t, "relations: pending (1 files)", state)
		return
	}
	require.Equal(t, "pending", state)
	require.Equal(t, "relations", fields["freshness_scope"])
	require.Equal(t, []any{f.file}, fields["pending_files"])
}
