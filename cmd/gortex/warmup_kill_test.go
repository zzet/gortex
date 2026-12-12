package main

import (
	"bufio"
	"crypto/sha256"
	"database/sql"
	"fmt"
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
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/killpoint"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

// Crash tests for a cold startup.
//
// A helper process (this test binary re-run on TestHelperWarmupKillChild)
// runs the production warmup over an empty store and parks at one test point
// of the crash-recovery test seam (internal/killpoint). The parent kills it
// there, checks the records the kill left, then starts again on the same
// store and requires the result to equal an uninterrupted cold startup with
// no record left.

const (
	warmupKillStoreEnv  = "GORTEX_TEST_WARMUP_KILL_STORE"
	warmupKillConfigEnv = "GORTEX_TEST_WARMUP_KILL_CONFIG"
	warmupKillWait      = 5 * time.Minute
)

// TestHelperWarmupKillChild is the helper process: one cold startup, armed
// from its environment, that must not return.
func TestHelperWarmupKillChild(t *testing.T) {
	storePath := os.Getenv(warmupKillStoreEnv)
	if storePath == "" {
		t.Skip("helper process for TestWarmupColdKillRearmsAfterReady")
	}
	logger := zap.New(zapcore.NewCore(zapcore.NewConsoleEncoder(zap.NewDevelopmentEncoderConfig()),
		zapcore.Lock(os.Stderr), zapcore.WarnLevel))
	phase := killpoint.ArmFromEnv(logger)
	require.NotEmpty(t, phase, "the helper must start armed")
	store, err := store_sqlite.Open(storePath)
	require.NoError(t, err)
	cm, err := config.NewConfigManager(os.Getenv(warmupKillConfigEnv))
	require.NoError(t, err)
	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	idx := indexer.New(store, reg, config.Default().Index, logger)
	mi := indexer.NewMultiIndexer(store, reg, idx.Search(), cm, logger)
	state := &daemonState{graph: store, indexer: idx, multiIndexer: mi, configManager: cm}
	_, _ = warmupDaemonState(state, logger, func() {})
	t.Fatalf("the startup finished without parking at %s", phase)
}

// killWarmupAt runs the helper over storePath until it parks at phase, then
// kills it (TerminateProcess on Windows) and waits for it.
func killWarmupAt(t *testing.T, storePath, configPath, phase string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperWarmupKillChild$", "-test.count=1")
	tmp := t.TempDir() // a killed process removes nothing it made
	cmd.Env = append(os.Environ(),
		"TMPDIR="+tmp, "TEMP="+tmp, "TMP="+tmp,
		warmupKillStoreEnv+"="+storePath,
		warmupKillConfigEnv+"="+configPath,
		killpoint.EnvVar+"="+phase)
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
			if strings.Contains(line, killpoint.ParkedMarker(phase)) {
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
			t.Fatalf("helper exited before parking at %s (%v):\nstderr:\n%s\nstdout:\n%s", phase, waitErr, <-transcript, stdout.String())
		}
	case <-time.After(warmupKillWait):
		t.Fatalf("helper did not park at %s within %s", phase, warmupKillWait)
	}
	require.NoError(t, cmd.Process.Kill())
	_ = cmd.Wait() // a killed process reports its signal, not success
	exited = true
}

// warmupKillRows is the base generation's row counts and a digest of its
// rows, read over a separate connection.
type warmupKillRows struct {
	nodes, edges int
	digest       string
}

func readWarmupKillRows(t *testing.T, path string) warmupKillRows {
	t.Helper()
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	var out warmupKillRows
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM nodes WHERE view_gen = 0`).Scan(&out.nodes))
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM edges WHERE view_gen = 0`).Scan(&out.edges))
	h := sha256.New()
	for _, q := range []string{
		`SELECT id, kind, repo_prefix, file_path FROM nodes WHERE view_gen = 0 ORDER BY id`,
		`SELECT from_id, to_id, kind FROM edges WHERE view_gen = 0 ORDER BY from_id, to_id, kind`,
	} {
		rows, err := db.Query(q)
		require.NoError(t, err)
		cols, err := rows.Columns()
		require.NoError(t, err)
		values := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range values {
			ptrs[i] = &values[i]
		}
		for rows.Next() {
			require.NoError(t, rows.Scan(ptrs...))
			fmt.Fprintln(h, values...)
		}
		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())
	}
	out.digest = fmt.Sprintf("%x", h.Sum(nil))
	return out
}

// A cold startup killed before its resolve, or after ready before its
// deferred passes, leaves the records that say what it still owed. Without
// the asynchronous contract core the contract registry lived only in memory,
// so the next start re-parses the repository before ready, and ends with the
// uninterrupted startup's graph and no record.
func TestWarmupColdKillRearmsAfterReady(t *testing.T) {
	t.Setenv("GORTEX_PARSER_ISOLATION", "0")
	t.Setenv("GORTEX_WARMUP_FULL_RETRACK", "")
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
	repo := filepath.Join(root, "repo")
	require.NoError(t, os.Mkdir(repo, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "main.go"),
		[]byte("package main\nfunc Main() { helper(); other() }\nfunc helper() { other() }\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "other.go"),
		[]byte("package main\nfunc other() {}\n"), 0o600))
	configPath := filepath.Join(root, "config.yaml")
	cm, err := config.NewConfigManager(configPath)
	require.NoError(t, err)
	require.NoError(t, cm.Global().AddRepo(config.RepoEntry{Path: repo}))
	require.NoError(t, cm.Global().Save(), "the helper reads the roster from the file")

	controlPath := filepath.Join(t.TempDir(), "store.sqlite")
	controlStore, err := store_sqlite.Open(controlPath)
	require.NoError(t, err)
	warmupWorkBoot(t, controlStore, cm)
	require.Empty(t, controlStore.AllRepoWork(), "control: a completed startup owes nothing")
	require.NoError(t, controlStore.Close())
	control := readWarmupKillRows(t, controlPath)
	require.Positive(t, control.nodes)

	for _, tc := range []struct {
		phase string
		// owed is what the repository's deferred record holds after the
		// kill; notOwed is what it must no longer hold.
		owed, notOwed []string
	}{
		{phase: "warmup_resolve", owed: []string{graph.DeferredPassContracts, graph.DeferredPassResolve}},
		{phase: "deferred_passes", owed: []string{graph.DeferredPassContracts}, notOwed: []string{graph.DeferredPassResolve}},
	} {
		t.Run(tc.phase, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "store.sqlite")
			killWarmupAt(t, path, configPath, tc.phase)

			store, err := store_sqlite.Open(path)
			require.NoError(t, err)
			t.Cleanup(func() { _ = store.Close() })
			_, found, err := store.GetRepoIndexState("repo")
			require.NoError(t, err)
			assert.True(t, found, "the cold drain published before the kill")
			work, ok := graph.FindRepoWork(store.RepoWork("repo"), graph.RepoWorkDeferredPasses)
			require.True(t, ok, "the kill left no deferred record")
			for _, pass := range tc.owed {
				assert.True(t, work.HasPass(pass), "the deferred record lost %s", pass)
			}
			for _, pass := range tc.notOwed {
				assert.False(t, work.HasPass(pass), "the deferred record still owes %s", pass)
			}
			_, global := globalWorkRow(t, store)
			assert.True(t, global, "the kill left no workspace record")

			logs := warmupWorkBoot(t, store, cm)
			reconciled := logs.FilterMessage("daemon: reconciled repo from snapshot").All()
			require.Len(t, reconciled, 1)
			fields := reconciled[0].ContextMap()
			assert.Equal(t, "full_retrack", fields["route"])
			assert.Equal(t, "deferred_contracts", fields["reason"])
			assert.Empty(t, store.AllRepoWork(), "the recovered startup left a record")
			assert.Equal(t, control, readWarmupKillRows(t, path), "the recovered graph differs from an uninterrupted cold startup")
		})
	}
}
