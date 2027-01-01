package main

import (
	"bufio"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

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
	languages.RegisterAll(reg)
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
		`SELECT from_id, to_id, kind FROM edges_text WHERE view_gen = 0 ORDER BY from_id, to_id, kind`,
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

// readWarmupCalls lists the base generation's call links.
func readWarmupCalls(t *testing.T, path string) []string {
	t.Helper()
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	defer db.Close()
	rows, err := db.Query(`SELECT from_id, to_id FROM edges_text WHERE view_gen = 0 AND kind = 'calls' ORDER BY from_id, to_id`)
	require.NoError(t, err)
	defer rows.Close()
	var calls []string
	for rows.Next() {
		var from, to string
		require.NoError(t, rows.Scan(&from, &to))
		calls = append(calls, from+" -> "+to)
	}
	require.NoError(t, rows.Err())
	return calls
}

// A warm startup replaces the changed files first and resolves what they
// reference once every repository is loaded. Killed in between, the files are
// current on disk and in the store, so the next startup has no changed file
// to go by and must still resolve them.
func TestWarmupKilledAfterReplacingFilesResolvesThemNextStart(t *testing.T) {
	t.Setenv("GORTEX_PARSER_ISOLATION", "0")
	t.Setenv("GORTEX_WARMUP_FULL_RETRACK", "")
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
	repo := filepath.Join(root, "repo")
	require.NoError(t, os.Mkdir(repo, 0o700))
	write := func(name, body string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(repo, name), []byte("package main\n"+body), 0o600))
	}
	write("main.go", "func Main() { helper() }\n")
	write("helper.go", "func helper() {}\n")
	// Never changed, but it calls into a file that is.
	write("caller.go", "func Caller() { helper() }\n")
	// Enough unchanged files that the startup replaces only the changed ones.
	for i := range 20 {
		write(fmt.Sprintf("other%d.go", i), fmt.Sprintf("func other%d() {}\n", i))
	}
	configPath := filepath.Join(root, "config.yaml")
	cm, err := config.NewConfigManager(configPath)
	require.NoError(t, err)
	require.NoError(t, cm.Global().AddRepo(config.RepoEntry{Path: repo}))
	require.NoError(t, cm.Global().Save(), "the helper reads the roster from the file")

	boot := func(path string) *observer.ObservedLogs {
		t.Helper()
		store, err := store_sqlite.Open(path)
		require.NoError(t, err)
		logs := warmupWorkBoot(t, store, cm)
		require.Empty(t, store.AllRepoWork(), "a completed startup owes nothing")
		require.NoError(t, store.Close())
		return logs
	}
	stores := t.TempDir()
	controlPath := filepath.Join(stores, "control.sqlite")
	killedPath := filepath.Join(stores, "killed.sqlite")
	boot(controlPath)
	boot(killedPath)

	write("main.go", "func Main() { helper(); added(); other3() }\n")
	write("helper.go", "func added() { other4() }\nfunc helper() { added() }\n")

	logs := boot(controlPath)
	frontier := logs.FilterMessage("daemon: warmup delta frontier").All()
	require.Len(t, frontier, 1)
	assert.Equal(t, true, frontier[0].ContextMap()["exact"], "an uninterrupted startup resolves the changed files only")
	assert.Empty(t, logs.FilterMessage("daemon: resuming workspace passes an interrupted startup left").All(),
		"an uninterrupted startup has nothing to resume")
	wantCalls := readWarmupCalls(t, controlPath)
	require.Contains(t, wantCalls, "repo/main.go::Main -> repo/helper.go::added")
	require.Contains(t, wantCalls, "repo/caller.go::Caller -> repo/helper.go::helper")

	killWarmupAt(t, killedPath, configPath, "warmup_files_replaced")
	require.NotEqual(t, wantCalls, readWarmupCalls(t, killedPath), "the kill came after the resolve")
	require.Equal(t, readWarmupKillRows(t, controlPath).nodes, readWarmupKillRows(t, killedPath).nodes,
		"the kill came before the files were replaced")

	store, err := store_sqlite.Open(killedPath)
	require.NoError(t, err)
	work, _ := globalWorkRow(t, store)
	assert.Equal(t, []string{"repo"}, work.Passes, "the kill left no record of what is owed")
	require.NoError(t, store.Close())

	boot(killedPath)
	assert.Equal(t, wantCalls, readWarmupCalls(t, killedPath), "the next startup left links open")
	assert.Equal(t, readWarmupKillRows(t, controlPath), readWarmupKillRows(t, killedPath),
		"the recovered graph differs from an uninterrupted startup")
}

// A changed file that cannot be read replaces nothing. The startup ends
// without a record all the same.
func TestWarmupWithOnlyUnreadableChangesLeavesNoRecord(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("chmod does not deny the read here")
	}
	t.Setenv("GORTEX_PARSER_ISOLATION", "0")
	t.Setenv("GORTEX_WARMUP_FULL_RETRACK", "")
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
	repo := filepath.Join(root, "repo")
	require.NoError(t, os.Mkdir(repo, 0o700))
	for i := range 5 {
		require.NoError(t, os.WriteFile(filepath.Join(repo, fmt.Sprintf("f%d.go", i)),
			fmt.Appendf(nil, "package main\nfunc f%d() {}\n", i), 0o600))
	}
	store := openWarmupWorkStore(t)
	cm, err := config.NewConfigManager(filepath.Join(root, "config.yaml"))
	require.NoError(t, err)
	require.NoError(t, cm.Global().AddRepo(config.RepoEntry{Path: repo}))
	warmupWorkBoot(t, store, cm)

	changed := filepath.Join(repo, "f0.go")
	require.NoError(t, os.WriteFile(changed, []byte("package main\nfunc f0() { f1() }\n"), 0o600))
	require.NoError(t, os.Chmod(changed, 0))
	t.Cleanup(func() { _ = os.Chmod(changed, 0o600) })
	logs := warmupWorkBoot(t, store, cm)
	reconciled := logs.FilterMessage("daemon: reconciled repo from snapshot").All()
	require.Len(t, reconciled, 1)
	assert.Equal(t, "scoped", reconciled[0].ContextMap()["route"])
	assert.Empty(t, store.AllRepoWork())
}
