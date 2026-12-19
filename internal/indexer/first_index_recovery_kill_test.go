//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/progress"
	"github.com/zzet/gortex/internal/search"
	"go.uber.org/zap"
)

type coldRecoveryKillReporter struct{ target, seen int }

func (r *coldRecoveryKillReporter) Report(stage string, done, _ int) {
	if stage != "building symbol fts" || done != 0 {
		return
	}
	r.seen++
	if r.seen != r.target {
		return
	}
	fmt.Fprintln(os.Stdout, "RECOVERY_KILL_READY")
	var b [1]byte
	_, _ = os.Stdin.Read(b[:])
	panic("kill barrier unexpectedly released")
}

func TestFirstIndexRecoveryKilledChild(t *testing.T) {
	mode := os.Getenv("GORTEX_TEST_RECOVERY_CHILD")
	if mode == "" {
		t.Skip("owned subprocess only")
	}
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
	t.Setenv("GORTEX_STREAMING_FLUSH", "0")
	mtimeStreamPersistEvery = 1 // make this tiny fixture commit progress before the final FTS barrier
	store, err := store_sqlite.Open(os.Getenv("GORTEX_TEST_RECOVERY_DB"))
	require.NoError(t, err)
	registry := parser.NewRegistry()
	registry.Register(languages.NewPythonExtractor())
	mi := NewMultiIndexer(store, registry, search.NewNull(), newTestConfigManager(t), zap.NewNop())
	if os.Getenv("GORTEX_TEST_RECOVERY_CORE") == "1" {
		mi.SetContractCoreRuntime(ContractCoreRuntimeHooks{})
	}
	batch := mode == "initial" || os.Getenv("GORTEX_TEST_RECOVERY_BATCH") == "1"
	if batch {
		mi.BeginParallelBatch()
	}
	reporter := &coldRecoveryKillReporter{target: 1}
	if mode == "resume" {
		reporter.target = 2
	}
	ctx := progress.WithReporter(t.Context(), reporter)
	entry := config.RepoEntry{Name: "repo", Path: os.Getenv("GORTEX_TEST_RECOVERY_ROOT")}
	if mode == "initial" {
		_, err = mi.TrackRepoCtx(ctx, entry)
	} else {
		_, err = mi.ReconcileRepoCtx(ctx, entry, store.LoadFileMtimes("repo"))
		if err == nil && batch {
			err = mi.RunPreEnrichResolve(ctx, map[string]struct{}{"repo": {}}, nil)
			if err == nil {
				mi.RunDeferredPassesAllResult(ctx)
				err = mi.RunGlobalResolveContext(ctx)
			}
			if err == nil {
				mi.EndBatchContext(ctx)
				err = mi.CompleteColdIndexes(ctx)
			}
		}
	}
	require.NoError(t, err)
	t.Fatal("child finished without reaching the kill barrier")
}

func killRecoveryProcess(t *testing.T, root, db, mode string, core, batch bool) {
	t.Helper()
	executable, err := os.Executable()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestFirstIndexRecoveryKilledChild$", "-test.timeout=45s")
	cmd.Env = append(os.Environ(), "GORTEX_TEST_RECOVERY_CHILD="+mode, "GORTEX_TEST_RECOVERY_ROOT="+root, "GORTEX_TEST_RECOVERY_DB="+db)
	if core {
		cmd.Env = append(cmd.Env, "GORTEX_TEST_RECOVERY_CORE=1")
	}
	if batch {
		cmd.Env = append(cmd.Env, "GORTEX_TEST_RECOVERY_BATCH=1")
	}
	input, err := cmd.StdinPipe()
	require.NoError(t, err)
	defer input.Close()
	output, err := cmd.StdoutPipe()
	require.NoError(t, err)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	ready := make(chan bool, 1)
	go func() {
		scanner := bufio.NewScanner(output)
		for scanner.Scan() {
			if scanner.Text() == "RECOVERY_KILL_READY" {
				ready <- true
				return
			}
		}
		ready <- false
	}()
	select {
	case ok := <-ready:
		if !ok {
			_ = cmd.Wait()
			t.Fatalf("child missed barrier: %s", stderr.String())
		}
	case <-ctx.Done():
		t.Fatal("kill barrier timed out")
	}
	require.NoError(t, cmd.Process.Kill())
	require.Error(t, cmd.Wait())
}

func TestFirstIndexRecoverySecondKillEquivalence(t *testing.T) {
	for _, core := range []bool{false, true} {
		for _, batch := range []bool{false, true} {
			t.Run(fmt.Sprintf("core=%t/batch=%t", core, batch), func(t *testing.T) {
				root := t.TempDir()
				writeFile(t, filepath.Join(root, "app.py"), "from flask import Flask\napp=Flask(__name__)\n@app.get('/ready')\ndef ready():\n    return helper()\ndef helper():\n    return 'yes'\n")
				writeFile(t, filepath.Join(root, "test_app.py"), "from app import ready\ndef test_ready():\n    assert ready() == 'yes'\n")
				dbPath := filepath.Join(t.TempDir(), "killed.sqlite")
				killRecoveryProcess(t, root, dbPath, "initial", core, batch)
				first, err := store_sqlite.Open(dbPath)
				require.NoError(t, err)
				prior := first.LoadFileMtimes("repo")
				require.Len(t, prior, 2)
				_, found, err := first.GetRepoIndexState("repo")
				require.NoError(t, err)
				require.False(t, found)
				require.NoError(t, first.Close())
				killRecoveryProcess(t, root, dbPath, "resume", core, batch)
				store, err := store_sqlite.Open(dbPath)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, store.Close()) })
				require.Equal(t, prior, store.LoadFileMtimes("repo"))
				_, found, err = store.GetRepoIndexState("repo")
				require.NoError(t, err)
				require.False(t, found)
				recovered := resumeColdRecoveryFixture(t, store, root, prior, core, batch)
				db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath)+"?mode=ro")
				require.NoError(t, err)
				defer db.Close()
				baseline, baselineDB := newFirstIndexStore(t)
				t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
				registry := parser.NewRegistry()
				registry.Register(languages.NewPythonExtractor())
				mi := NewMultiIndexer(baseline, registry, search.NewNull(), newTestConfigManager(t), zap.NewNop())
				t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
				if core {
					mi.SetContractCoreRuntime(ContractCoreRuntimeHooks{})
				}
				_, err = mi.TrackRepoCtx(t.Context(), config.RepoEntry{Name: "repo", Path: root})
				require.NoError(t, err)
				require.Equal(t, diskBulkSnapshot(t, baselineDB), diskBulkSnapshot(t, db))
				if core {
					require.Equal(t, completedColdContractSnapshot(t, mi, baseline, root), completedColdContractSnapshot(t, recovered, store, root))
				} else {
					require.ElementsMatch(t, baseline.NodesByKinds([]graph.NodeKind{graph.KindContract}), store.NodesByKinds([]graph.NodeKind{graph.KindContract}))
				}
			})
		}
	}
}
