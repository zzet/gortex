package indexer

import (
	"bufio"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/killpoint"
	"github.com/zzet/gortex/internal/search"
)

// Crash tests for a whole-repository re-track.
//
// A helper process (this test binary re-run on TestHelperRetrackKillChild)
// re-tracks a small repository in a store an uninterrupted index left, and
// parks at one test point of the crash-recovery test seam
// (internal/killpoint). The parent kills it there, checks that the store
// holds the state that point describes (which proves the point fired where
// it claims), then restarts on the same store and requires the recovery to
// reproduce the uninterrupted index and to leave no record behind.

const (
	retrackKillStoreEnv = "GORTEX_TEST_RETRACK_KILL_STORE"
	retrackKillRepoEnv  = "GORTEX_TEST_RETRACK_KILL_REPO"
	retrackKillModeEnv  = "GORTEX_TEST_RETRACK_KILL_MODE"
	// retrackKillReadyLine is what a helper that parks in its own code, not
	// at a test point, prints once it is there.
	retrackKillReadyLine = "retrack-kill-child: ready to be killed"
	// retrackKillPrefix is the repository's prefix in every kill test.
	retrackKillPrefix = "repo"
)

// How the helper re-tracks the repository.
const (
	// retrackModeIndexRepo is an explicit index_repository of a repository
	// a restart registered: the eviction runs before the rebuild.
	retrackModeIndexRepo = "index_repo"
	// retrackModeFullRetrack is the restart route that re-parses the whole
	// repository (forced with GORTEX_WARMUP_FULL_RETRACK): the shadow drain
	// evicts the old rows page by page right before it writes.
	retrackModeFullRetrack = "full_retrack"
)

// retrackKillFiles is the fixture: enough nodes and edges that one-row
// batches stop every phase between its first and last write.
var retrackKillFiles = map[string]string{
	"main.go": "package sample\n\nfunc Alpha() {}\n\nfunc Beta() { Alpha() }\n\nfunc Gamma() { Beta(); Alpha() }\n",
	"box.go":  "package sample\n\ntype Box struct{ N int }\n\nfunc (b *Box) Get() int { return b.N }\n\nfunc Use() int { b := &Box{}; return b.Get() + Delta() }\n",
	"util.go": "package sample\n\nfunc Delta() int { Gamma(); return 1 }\n",
}

// TestHelperRetrackKillChild is the helper process. It opens the store named
// in its environment, re-tracks the repository the way its mode says and
// must not return: the seam parks it at the armed phase.
func TestHelperRetrackKillChild(t *testing.T) {
	storePath := os.Getenv(retrackKillStoreEnv)
	if storePath == "" {
		t.Skip("helper process for the re-track crash tests")
	}
	logger := retrackKillChildLogger()
	phase := killpoint.ArmFromEnv(logger)
	require.NotEmpty(t, phase, "the helper must start armed")
	// One-row batches and eviction pages: the small fixture would otherwise
	// pass every phase in one write.
	persistChunkRows = 1
	defer store_sqlite.SetShadowEvictBatchRowsForTest(1)()

	store, err := store_sqlite.Open(storePath)
	require.NoError(t, err)
	entry := config.RepoEntry{Path: os.Getenv(retrackKillRepoEnv), Name: retrackKillPrefix}
	cm := newTestConfigManager(t)
	cm.Global().ReplaceRepos([]config.RepoEntry{entry})
	mi := NewMultiIndexer(graph.Store(store), newTestRegistry(), search.NewNull(), cm, logger)
	prior := store.LoadFileMtimes(retrackKillPrefix)
	require.NotEmpty(t, prior, "the helper needs the mtimes an earlier index left")
	switch mode := os.Getenv(retrackKillModeEnv); mode {
	case retrackModeIndexRepo:
		_, err = mi.ReconcileRepoCtx(t.Context(), entry, prior)
		require.NoError(t, err)
		_, err = mi.IndexRepo(retrackKillPrefix)
	case retrackModeFullRetrack:
		_, err = mi.ReconcileRepoCtx(t.Context(), entry, prior)
	default:
		t.Fatalf("unknown helper mode %q", mode)
	}
	t.Fatalf("the re-track finished without parking at %s (err=%v)", phase, err)
}

// retrackKillChildLogger logs warnings and the seam's lines to stderr, where
// the parent watches for the parked line.
func retrackKillChildLogger() *zap.Logger {
	return zap.New(zapcore.NewCore(
		zapcore.NewConsoleEncoder(zap.NewDevelopmentEncoderConfig()),
		zapcore.Lock(os.Stderr), zapcore.WarnLevel))
}

// retrackKillWait bounds how long a helper may take to reach its point.
const retrackKillWait = 5 * time.Minute

// killChildWhenReady re-runs this test binary on helper with env added,
// waits until a stderr line contains ready, then kills the process
// (TerminateProcess on Windows) and waits for it before the caller touches
// the store.
func killChildWhenReady(t *testing.T, helper, ready string, env ...string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^"+helper+"$", "-test.count=1")
	// The helper's own temporary files go under this test's directory: a
	// killed process removes nothing.
	tmp := t.TempDir()
	cmd.Env = append(append(os.Environ(), "TMPDIR="+tmp, "TEMP="+tmp, "TMP="+tmp, "GORTEX_PARSER_ISOLATION=0"), env...)
	// Backstop: Wait returns this long after the process exits even if a
	// grandchild still holds its pipes.
	cmd.WaitDelay = 10 * time.Second
	stderr, err := cmd.StderrPipe()
	require.NoError(t, err)
	var stdout strings.Builder
	cmd.Stdout = &stdout
	require.NoError(t, cmd.Start())
	exited := false
	defer func() {
		if !exited {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	parked := make(chan struct{}, 1)
	transcript := make(chan string, 1)
	go func() {
		var seen strings.Builder
		scanner := bufio.NewScanner(stderr)
		scanner.Buffer(make([]byte, 64<<10), 1<<20)
		for scanner.Scan() {
			line := scanner.Text()
			seen.WriteString(line + "\n")
			if strings.Contains(line, ready) {
				select {
				case parked <- struct{}{}:
				default:
				}
			}
		}
		transcript <- seen.String()
		close(parked)
	}()
	select {
	case _, ok := <-parked:
		if !ok {
			// The scanner can stop with the helper still alive (a stderr
			// line over its buffer): kill it before waiting.
			_ = cmd.Process.Kill()
			waitErr := cmd.Wait()
			exited = true
			t.Fatalf("helper exited before %q (%v):\nstderr:\n%s\nstdout:\n%s", ready, waitErr, <-transcript, stdout.String())
		}
	case <-time.After(retrackKillWait):
		t.Fatalf("helper did not reach %q within %s", ready, retrackKillWait)
	}
	require.NoError(t, cmd.Process.Kill())
	_ = cmd.Wait() // a killed process reports its signal, not success
	exited = true
}

// retrackRows is what a recovered store must agree on with an uninterrupted
// index: the base generation's row counts and a digest of its rows.
type retrackRows struct {
	nodes, edges int
	digest       string
}

// readRetrackRows reads the base generation's rows over a separate
// connection, bypassing the store's cached counters.
func readRetrackRows(t *testing.T, path string) retrackRows {
	t.Helper()
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	var out retrackRows
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM nodes WHERE view_gen = 0`).Scan(&out.nodes))
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM edges WHERE view_gen = 0`).Scan(&out.edges))
	h := sha256.New()
	for _, q := range []string{
		`SELECT id, kind, repo_prefix, file_path FROM nodes WHERE view_gen = 0 ORDER BY id`,
		`SELECT from_id, to_id, kind FROM edges WHERE view_gen = 0 ORDER BY from_id, to_id, kind`,
	} {
		digestRetrackRows(t, db, q, h)
	}
	out.digest = fmt.Sprintf("%x", h.Sum(nil))
	return out
}

func digestRetrackRows(t *testing.T, db *sql.DB, query string, w io.Writer) {
	t.Helper()
	rows, err := db.Query(query)
	require.NoError(t, err)
	defer rows.Close()
	cols, err := rows.Columns()
	require.NoError(t, err)
	values := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range values {
		ptrs[i] = &values[i]
	}
	for rows.Next() {
		require.NoError(t, rows.Scan(ptrs...))
		fmt.Fprintln(w, values...)
	}
	require.NoError(t, rows.Err())
}

// retrackKillFixture writes the fixture repository and returns its config
// entry and manager.
func retrackKillFixture(t *testing.T) (config.RepoEntry, *config.ConfigManager) {
	t.Helper()
	root := t.TempDir()
	for name, text := range retrackKillFiles {
		writeFile(t, filepath.Join(root, name), text)
	}
	entry := config.RepoEntry{Path: root, Name: retrackKillPrefix}
	cm := newTestConfigManager(t)
	cm.Global().ReplaceRepos([]config.RepoEntry{entry})
	return entry, cm
}

// seedRetrackStore indexes the repository once into a new store under the
// test's directory, the way a completed track leaves it, closes the store and
// returns its path.
func seedRetrackStore(t *testing.T, cm *config.ConfigManager) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "store.sqlite")
	store, err := store_sqlite.Open(path)
	require.NoError(t, err)
	seed := NewMultiIndexer(graph.Store(store), newTestRegistry(), search.NewNull(), cm, zap.NewNop())
	_, err = seed.IndexAll()
	require.NoError(t, err)
	require.NoError(t, seed.Close(t.Context()))
	require.Empty(t, store.RepoWork(retrackKillPrefix), "control: a completed index owes nothing")
	require.NoError(t, store.Close())
	return path
}

// A kill at each point of a re-track leaves the state that point describes,
// and the next start recovers the uninterrupted index from it.
func TestRetrackKillAtPhase(t *testing.T) {
	// The parent's restarts must take the route the records choose, not a
	// forced one; only the full-retrack helper sets the switch.
	t.Setenv("GORTEX_WARMUP_FULL_RETRACK", "")
	entry, cm := retrackKillFixture(t)
	controlPath := seedRetrackStore(t, cm)
	control := readRetrackRows(t, controlPath)
	require.Positive(t, control.nodes)
	require.Greater(t, control.edges, 1, "the fixture needs more than one edge batch")

	type phaseCase struct {
		phase string
		mode  string
		// killed checks the store the kill left, before the restart.
		killed func(t *testing.T, store *store_sqlite.Store, rows retrackRows)
		// recovered checks the restart's route and reason.
		recovered func(t *testing.T, route, reason string)
	}
	retrackRecordHeld := func(t *testing.T, store *store_sqlite.Store) {
		t.Helper()
		work, ok := graph.FindRepoWork(store.RepoWork(retrackKillPrefix), graph.RepoWorkRetrack)
		require.True(t, ok, "the cut-short re-track left no record")
		assert.Equal(t, graph.RetrackPhaseReplace, work.Phase)
	}
	freshness := func(t *testing.T, store *store_sqlite.Store) bool {
		t.Helper()
		_, found, err := store.GetRepoIndexState(retrackKillPrefix)
		require.NoError(t, err)
		return found
	}
	byRecord := func(t *testing.T, route, reason string) {
		t.Helper()
		assert.Equal(t, "full_retrack", route)
		assert.Equal(t, "retrack_marker", reason)
	}
	cases := []phaseCase{
		{
			phase: "indexrepo_evicted", mode: retrackModeIndexRepo,
			killed: func(t *testing.T, store *store_sqlite.Store, rows retrackRows) {
				retrackRecordHeld(t, store)
				assert.True(t, freshness(t, store), "the eviction before an explicit re-index keeps the freshness row")
				assert.Zero(t, store.RepoMemoryEstimate(retrackKillPrefix).NodeCount, "the repository's rows are evicted")
			},
			recovered: byRecord,
		},
		{
			phase: "eviction", mode: retrackModeFullRetrack,
			killed: func(t *testing.T, store *store_sqlite.Store, rows retrackRows) {
				retrackRecordHeld(t, store)
				assert.False(t, freshness(t, store), "the shadow eviction removes the freshness row first")
				assert.Less(t, rows.nodes+rows.edges, control.nodes+control.edges, "the first eviction page removed nothing")
				assert.Positive(t, rows.nodes, "one eviction page removed the whole repository")
			},
			recovered: byRecord,
		},
		{
			phase: "node_loop", mode: retrackModeFullRetrack,
			killed: func(t *testing.T, store *store_sqlite.Store, rows retrackRows) {
				retrackRecordHeld(t, store)
				assert.False(t, freshness(t, store))
				assert.Positive(t, rows.nodes, "the first node batch is not durable")
				assert.Less(t, rows.nodes, control.nodes, "the node drain went past its first batch")
				assert.Zero(t, rows.edges, "edges were written before the node drain finished")
			},
			recovered: byRecord,
		},
		{
			phase: "edge_loop", mode: retrackModeFullRetrack,
			killed: func(t *testing.T, store *store_sqlite.Store, rows retrackRows) {
				retrackRecordHeld(t, store)
				assert.False(t, freshness(t, store))
				assert.GreaterOrEqual(t, rows.nodes, control.nodes, "the node drain did not finish before the edges")
				assert.Positive(t, rows.edges, "the first edge batch is not durable")
				assert.Less(t, rows.edges, control.edges, "the edge drain went past its first batch")
			},
			recovered: byRecord,
		},
		{
			phase: "fts", mode: retrackModeFullRetrack,
			killed: func(t *testing.T, store *store_sqlite.Store, rows retrackRows) {
				retrackRecordHeld(t, store)
				assert.False(t, freshness(t, store), "no index state before the search index is built")
				assert.Equal(t, control.nodes, rows.nodes, "the graph is complete before the search index")
				assert.Equal(t, control.edges, rows.edges, "the graph is complete before the search index")
			},
			recovered: byRecord,
		},
		{
			phase: "published", mode: retrackModeFullRetrack,
			killed: func(t *testing.T, store *store_sqlite.Store, rows retrackRows) {
				assert.True(t, freshness(t, store), "the publish committed the freshness row")
				assert.Empty(t, store.RepoWork(retrackKillPrefix), "the publish ends the re-track record in the same transaction")
				assert.Equal(t, control, rows, "the graph is complete at the publish")
			},
			recovered: func(t *testing.T, route, reason string) {
				t.Helper()
				assert.NotEqual(t, "full_retrack", route, "a published repository needs no re-parse")
				assert.Empty(t, reason)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.phase, func(t *testing.T) {
			path := seedRetrackStore(t, cm)
			env := []string{
				retrackKillStoreEnv + "=" + path,
				retrackKillRepoEnv + "=" + entry.Path,
				retrackKillModeEnv + "=" + tc.mode,
				killpoint.EnvVar + "=" + tc.phase,
			}
			if tc.mode == retrackModeFullRetrack {
				env = append(env, "GORTEX_WARMUP_FULL_RETRACK=1")
			}
			killChildWhenReady(t, "TestHelperRetrackKillChild", killpoint.ParkedMarker(tc.phase), env...)

			// The restart opens the store the kill left.
			store, err := store_sqlite.Open(path)
			require.NoError(t, err)
			t.Cleanup(func() { _ = store.Close() })
			killed := readRetrackRows(t, path)
			t.Logf("after the kill: nodes=%d edges=%d (uninterrupted: nodes=%d edges=%d)", killed.nodes, killed.edges, control.nodes, control.edges)
			tc.killed(t, store, killed)

			prior := store.LoadFileMtimes(retrackKillPrefix)
			require.NotEmpty(t, prior, "the kill left no mtimes; the restart would take a cold track instead")
			_, logs := restartReconcile(t, store, cm, entry, prior)
			route, reason := reconcileRoute(t, logs)
			t.Logf("restart route=%s reason=%s", route, reason)
			tc.recovered(t, route, reason)
			assert.Equal(t, control, readRetrackRows(t, path), "the recovered repository differs from an uninterrupted index")
			assert.Empty(t, store.RepoWork(retrackKillPrefix), "the recovery left a record")
			assert.True(t, freshness(t, store), "the recovery published no freshness row")
		})
	}
}
