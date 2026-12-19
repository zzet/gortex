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

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/query"
)

// readBuiltRetirementStore can pause the watcher's eviction of one file, or
// the first projection retirement pass between selecting its entries and
// dropping them.
type readBuiltRetirementStore struct {
	*store_sqlite.Store
	path            string
	holdEviction    atomic.Bool
	holdRetirement  atomic.Bool
	entered         chan struct{}
	release         chan struct{}
	releaseOnceFunc func()
}

func (s *readBuiltRetirementStore) pause() {
	close(s.entered)
	<-s.release
}

func (s *readBuiltRetirementStore) EvictFiles(paths []string) (int, int) {
	if slices.Contains(paths, s.path) && s.holdEviction.CompareAndSwap(true, false) {
		s.pause()
	}
	return s.Store.EvictFiles(paths)
}

func (s *readBuiltRetirementStore) validateProjectionRetirement() error {
	if s.holdRetirement.CompareAndSwap(true, false) {
		s.pause()
	}
	return nil
}

// readBuiltRetirementWatcher records the watcher snapshots the server reads,
// so the test can tell whether a generation was admitted during a read.
type readBuiltRetirementWatcher struct {
	*indexer.Watcher
	relations *relationGenerationWitness
	catchUp   <-chan indexer.MutationResult
}

func (w *readBuiltRetirementWatcher) TierPaths() map[string]indexer.MutationTierState {
	return w.relations.observe(w.Watcher.TierPaths())
}

func (w *readBuiltRetirementWatcher) EnqueueToolMutation(ctx context.Context, path string) (*indexer.MutationTicket, error) {
	if w.catchUp != nil {
		return (mutationTestWatcher{done: w.catchUp}).EnqueueToolMutation(ctx, path)
	}
	return w.Watcher.EnqueueToolMutation(ctx, path)
}

const (
	readBuiltHead = "package main\n\nfunc Target() {}\n\n"
	readBuiltOld  = "func Changed() int { return 1 }"
	readBuiltNew  = "func Changed() int {\n\tTarget()\n\treturn 2\n}\n\nfunc Added() {}"
)

// readBuiltReply is one read's evidence: whether it was refused, its
// relation state, and whether its rows are the old or the new file.
type readBuiltReply struct {
	tool    string
	refusal string
	state   string
	reason  string // "store_busy" when the store read ran out of time
	layout  string // "old", "new", or a description of rows that are neither
	body    string
	err     error
}

type readBuiltRetirementFixture struct {
	s       *Server
	store   *readBuiltRetirementStore
	watcher *readBuiltRetirementWatcher
	ctx     context.Context
	path    string
	key     string
}

func newReadBuiltRetirementFixture(t *testing.T, content string, catchUp <-chan indexer.MutationResult) *readBuiltRetirementFixture {
	t.Helper()
	selectedProjectionRegistry(t)
	t.Setenv("GORTEX_QUERY_LOG", filepath.Join(t.TempDir(), "query-log.jsonl"))
	t.Setenv(batchTransactionDirEnv, filepath.Join(t.TempDir(), "transactions"))
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	path := filepath.Join(root, "main.go")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	sql, err := store_sqlite.Open(filepath.Join(t.TempDir(), "read-built.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sql.Close()) })
	store := &readBuiltRetirementStore{Store: sql, path: "main.go", entered: make(chan struct{}), release: make(chan struct{})}
	store.releaseOnceFunc = sync.OnceFunc(func() { close(store.release) })
	logger := zap.NewNop()
	idx := indexer.New(store, testRegistry(), config.Default().Index, logger)
	t.Cleanup(idx.Close)
	_, err = idx.Index(root)
	require.NoError(t, err)
	s := NewServer(query.NewEngine(store), store, idx, nil, logger, nil)
	t.Cleanup(func() { s.DrainBackground(); s.queryLog.Close() })
	s.editAckMode = config.EditAckLocal
	watchRoot := root
	if catchUp != nil {
		// Neither native events nor adaptive polling may publish the deleted
		// file ahead of the independent, explicitly admitted watcher ticket.
		watchRoot = t.TempDir()
		t.Setenv("GORTEX_FORCE_FSNOTIFY", "1")
	}
	native, err := indexer.NewWatcher(idx, config.WatchConfig{Enabled: catchUp == nil, DebounceMs: 5}, logger)
	require.NoError(t, err)
	require.NoError(t, native.Start([]string{watchRoot}))
	t.Cleanup(func() { store.releaseOnceFunc(); require.NoError(t, native.Stop()) })
	if catchUp != nil {
		require.Empty(t, native.DegradedReason(), "failed-ticket fixture requires native startup without fallback polling")
	}
	watcher := &readBuiltRetirementWatcher{Watcher: native, relations: newRelationGenerationWitness(path), catchUp: catchUp}
	s.SetWatcher(watcher)

	const session = "read-built-retirement"
	require.NoError(t, s.ConnectSession(session, func([]byte) error { return nil }))
	t.Cleanup(func() { s.DisconnectSession(session) })
	s.NoteSessionToolPolicy(session, "all", "defer")
	ctx, cancel := context.WithTimeout(s.WithClientSession(WithSessionID(t.Context(), session), session), 20*time.Second)
	t.Cleanup(cancel)
	require.NotNil(t, s.MCPServer().HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"read-built-retirement","version":"1"}}}`)))
	return &readBuiltRetirementFixture{s: s, store: store, watcher: watcher, ctx: ctx, path: path, key: pathkey.MutationKey(path)}
}

func (f *readBuiltRetirementFixture) awaitPause(t *testing.T) {
	t.Helper()
	select {
	case <-f.store.entered:
	case <-f.ctx.Done():
		t.Fatal("the held publication step was not reached")
	}
}

func (f *readBuiltRetirementFixture) awaitNoGeneration(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool { return f.watcher.TierState(f.path).Generation == 0 },
		5*time.Second, 5*time.Millisecond, "the watcher kept an admitted generation for the file")
}

// recovered reads the file summary until a reply carries no relation state.
// A reply may carry one only when the server's own freshness snapshots for
// that read saw a generation admitted during it (a native event can still mark
// the projection suspect, and its re-check admits a catch-up for the same
// bytes; FSEvents can also deliver the event late, after the file's last
// ticket finished, and the watcher admits it as a new generation); the next
// reply after that generation publishes is scored again. A reply whose store
// read ran out of time is labelled as such and read again.
func (f *readBuiltRetirementFixture) recovered(t *testing.T) {
	t.Helper()
	for attempt := range 5 {
		f.awaitNoGeneration(t)
		admitted := f.watcher.relations.generation()
		reply := f.read(t, 20+attempt, "get_file_summary")
		require.Empty(t, reply.refusal, "a read after publication was refused")
		if reply.storeBusy() {
			continue
		}
		require.Equal(t, "new", reply.layout, "a reply after publication returned stale rows: %s", reply.body)
		if reply.state == "" {
			return
		}
		require.Greater(t, f.watcher.relations.generation(), admitted,
			"a reply after publication kept a relation state no generation admitted during its read explains: %s", reply.state)
	}
	t.Fatal("replies after publication kept admitting catch-up generations")
}

// storeBusy reports a reply whose store read ran out of time. It is labelled
// pending and incomplete, so its rows may be partial; it is never silent.
func (r readBuiltReply) storeBusy() bool {
	return r.state == "pending" && r.reason == "store_busy"
}

func (f *readBuiltRetirementFixture) read(t *testing.T, id int, tool string) readBuiltReply {
	t.Helper()
	reply := f.readReply(id, tool)
	require.NoError(t, reply.err, tool)
	return reply
}

// readReply issues one registered read of main.go in JSON and classifies it.
// The only refusals it accepts are the typed retriable projection refusals;
// they show no rows, so they can never be silent stale.
func (f *readBuiltRetirementFixture) readReply(id int, tool string) readBuiltReply {
	reply := readBuiltReply{tool: tool}
	args := map[string]any{"format": "json", "max_bytes": 0}
	switch tool {
	case "get_file_summary":
		args["path"] = "main.go"
	case "get_callers":
		args["id"] = "main.go::Target"
	case "get_call_chain":
		args["id"] = "main.go::Changed"
		args["depth"] = 2
	}
	result, err := externalVersionRegisteredCall(f.s, f.ctx, id, tool, args)
	if err != nil {
		reply.err = err
		return reply
	}
	if result.IsError {
		reply.refusal = resultText(result)
		if !strings.Contains(reply.refusal, projectionSuperseded.Error()) && !strings.Contains(reply.refusal, errProjectedSourceMoved.Error()) {
			reply.err = fmt.Errorf("%s: unexpected refusal: %s", tool, reply.refusal)
		}
		return reply
	}
	body, ok := singleTextContent(result)
	if !ok {
		reply.err = fmt.Errorf("%s: reply has no single text body", tool)
		return reply
	}
	reply.body = body[:min(len(body), 2048)]
	var payload map[string]any
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		reply.err = fmt.Errorf("%s: %w", tool, err)
		return reply
	}
	fields := payload
	if rider, ok := payload["freshness"].(map[string]any); ok && rider["graph_freshness"] != nil {
		fields = rider
	}
	reply.state, _ = fields["graph_freshness"].(string)
	reply.reason, _ = fields["reason"].(string)
	if reply.state != "" && (fields["freshness_scope"] != "relations" || !slices.Equal(stringValues(fields["pending_files"]), []string{"main.go"})) {
		reply.err = fmt.Errorf("%s: relation state %q with scope %v for files %v", tool, reply.state, fields["freshness_scope"], fields["pending_files"])
		return reply
	}
	reply.layout = readBuiltLayout(tool, payload)
	return reply
}

func stringValues(value any) []string {
	values, _ := value.([]any)
	out := make([]string, 0, len(values))
	for _, v := range values {
		s, _ := v.(string)
		out = append(out, s)
	}
	return out
}

// readBuiltLayout names which version of main.go a reply's rows describe.
// Old: Changed on line 5 alone, calling nothing. New: Changed on lines 5-8
// calling Target, and Added on line 10.
func readBuiltLayout(tool string, payload map[string]any) string {
	nodes := map[string]map[string]any{}
	values, _ := payload["nodes"].([]any)
	for _, value := range values {
		if node, ok := value.(map[string]any); ok {
			if id, _ := node["id"].(string); id != "" {
				nodes[id] = node
			}
		}
	}
	calls := 0
	edges, _ := payload["edges"].([]any)
	for _, value := range edges {
		if edge, ok := value.(map[string]any); ok && edge["kind"] == "calls" && edge["from"] == "main.go::Changed" && edge["to"] == "main.go::Target" {
			calls++
		}
	}
	switch tool {
	case "get_file_summary":
		changed, added := nodes["main.go::Changed"], nodes["main.go::Added"]
		if changed == nil {
			return fmt.Sprintf("no Changed row in %d nodes", len(nodes))
		}
		switch {
		case changed["end_line"] == float64(5) && added == nil:
			return "old"
		case changed["end_line"] == float64(8) && added != nil && added["start_line"] == float64(10):
			return "new"
		}
		return fmt.Sprintf("Changed ends on %v, Added %v", changed["end_line"], added != nil)
	default:
		switch calls {
		case 0:
			return "old"
		case 1:
			return "new"
		}
		return fmt.Sprintf("%d Changed -> Target edges", calls)
	}
}
