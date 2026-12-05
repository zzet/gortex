package indexer

import (
	"bufio"
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// This wrapper witnesses a real committed mtime batch. The child blocks after
// the commit with its cold window open; only the parent can SIGKILL it.
type diskBulkKillWitness struct{ *store_sqlite.Store }

func (s *diskBulkKillWitness) BulkSetFileMtimes(repo string, mtimes map[string]int64) error {
	paths := make([]string, 0, len(mtimes))
	for path := range mtimes {
		paths = append(paths, repo+"/"+path)
	}
	rows, err := s.FileMetasByPaths(repo, paths)
	if err != nil {
		return err
	}
	for _, path := range paths {
		if row, ok := rows[path]; !ok || row.ContentHash == "" {
			return fmt.Errorf("mtime preceded durable metadata for %s", path)
		}
	}
	if err := s.Store.BulkSetFileMtimes(repo, mtimes); err != nil {
		return err
	}
	if s.BulkLoadWindow() != "cold" {
		return fmt.Errorf("expected cold window at kill barrier")
	}
	fmt.Fprintln(os.Stdout, "COLD_MTIMES_COMMITTED")
	var b [1]byte
	_, _ = os.Stdin.Read(b[:])
	return fmt.Errorf("kill barrier unexpectedly released")
}

func TestFirstIndexDiskTargetKilledChild(t *testing.T) {
	if os.Getenv("GORTEX_TEST_COLD_KILL") != "1" {
		t.Skip("owned subprocess only")
	}
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
	t.Setenv("GORTEX_STREAMING_FLUSH", "0")
	mtimeStreamPersistEvery = parseGraphBatchFiles
	s, err := store_sqlite.Open(os.Getenv("GORTEX_TEST_COLD_DB"))
	require.NoError(t, err)
	// Deliberately no Close: the parent kills this process inside a live window.
	idx := newFirstIndexBulkIndexer(t, &diskBulkKillWitness{s}, "repo")
	_, err = idx.IndexCtx(t.Context(), os.Getenv("GORTEX_TEST_COLD_ROOT"))
	require.NoError(t, err)
	t.Fatal("child reached end instead of kill barrier")
}

type diskBulkCountingExtractor struct {
	parser.Extractor
	mu    sync.Mutex
	paths map[string]int
}

func (e *diskBulkCountingExtractor) Extract(path string, src []byte) (*parser.ExtractionResult, error) {
	e.mu.Lock()
	e.paths[path]++
	e.mu.Unlock()
	return e.Extractor.Extract(path, src)
}

func TestFirstIndexDiskTargetKilledResume(t *testing.T) {
	t.Setenv("GORTEX_SQLITE_LAZY_INDEXES", "1")
	root := diskBulkRepo(t, parseGraphBatchFiles*3)
	for i := range parseGraphBatchFiles * 3 {
		writeFile(t, filepath.Join(root, fmt.Sprintf("file%04d.py", i)), fmt.Sprintf("def fetch%d(url):\n    return helper%d(url)\ndef helper%d(url):\n    return url\n", i, i, i))
	}
	dbPath := filepath.Join(t.TempDir(), "killed.sqlite")
	executable, err := os.Executable()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestFirstIndexDiskTargetKilledChild$", "-test.timeout=40s")
	cmd.Env = append(os.Environ(), "GORTEX_TEST_COLD_KILL=1", "GORTEX_TEST_COLD_DB="+dbPath, "GORTEX_TEST_COLD_ROOT="+root)
	input, err := cmd.StdinPipe()
	require.NoError(t, err)
	defer input.Close()
	output, err := cmd.StdoutPipe()
	require.NoError(t, err)
	childLog, err := os.Create(filepath.Join(t.TempDir(), "child.log"))
	require.NoError(t, err)
	defer childLog.Close()
	cmd.Stderr = childLog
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
			if scanner.Text() == "COLD_MTIMES_COMMITTED" {
				ready <- true
				return
			}
		}
		ready <- false
	}()
	select {
	case ok := <-ready:
		require.True(t, ok, "child exited before durable barrier")
	case <-ctx.Done():
		t.Fatal("timed out waiting for committed mtime barrier")
	}
	require.NoError(t, cmd.Process.Kill())
	require.Error(t, cmd.Wait(), "SIGKILL must not be a successful graceful exit")

	s, err := store_sqlite.Open(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	prior := s.LoadFileMtimes("repo")
	require.Len(t, prior, parseGraphBatchFiles)
	_, found, err := s.GetRepoIndexState("repo")
	require.NoError(t, err)
	require.False(t, found)
	require.Equal(t, "none", s.BulkLoadWindow())
	retained := make([]string, 0, len(prior))
	for path := range prior {
		retained = append(retained, path)
	}
	slices.Sort(retained)
	changedPath, deletedPath := retained[0], retained[1]
	writeFile(t, filepath.Join(root, changedPath), "def changed(url):\n    return url\n")
	require.NoError(t, os.Remove(filepath.Join(root, deletedPath)))
	// Open repairs the dense indexes; the file-generation index remains lazy.
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath)+"?mode=ro")
	require.NoError(t, err)
	defer db.Close()
	require.Contains(t, firstIndexSchemaIndexes(t, db), "edges_by_kind")
	t.Cleanup(s.SetBatchWriteHookForTest(func(int, int) error {
		if firstIndexBulkActive(t, s) {
			t.Error("resume must not open a cold window")
		}
		return nil
	}))
	counter := &diskBulkCountingExtractor{Extractor: languages.NewPythonExtractor(), paths: make(map[string]int)}
	reg := parser.NewRegistry()
	reg.Register(counter)
	logs, observed := observer.New(zap.InfoLevel)
	mi := NewMultiIndexer(s, reg, search.NewNull(), newTestConfigManager(t), zap.New(logs))
	t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
	result, err := mi.ReconcileRepoCtx(t.Context(), config.RepoEntry{Name: "repo", Path: root}, prior)
	require.NoError(t, err)
	require.False(t, result.FullRetrack)
	entries := observed.FilterMessage("daemon: reconciled repo from snapshot").All()
	require.Len(t, entries, 1)
	require.Equal(t, "interrupted_scoped", entries[0].ContextMap()["route"])
	counter.mu.Lock()
	extracted := make(map[string]int, len(counter.paths))
	for path, n := range counter.paths {
		extracted[path] = n
	}
	counter.mu.Unlock()
	require.Len(t, extracted, parseGraphBatchFiles*2+1, "only missing and changed files should be extracted")
	require.Positive(t, extracted[changedPath])
	for path := range prior {
		if path == changedPath {
			continue
		}
		require.Zero(t, extracted[path], "committed file reparsed: %s", path)
	}
	require.Len(t, s.LoadFileMtimes("repo"), parseGraphBatchFiles*3-1)
	require.Eventually(t, func() bool { return s.LazyIndexStats().Present }, 45*time.Second, 50*time.Millisecond)

	// Compare with an uninterrupted direct build using identical source paths.
	clean, cleanDB := newFirstIndexStore(t)
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
	_, err = newFirstIndexBulkIndexer(t, clean, "repo").IndexCtx(t.Context(), root)
	require.NoError(t, err)
	require.Equal(t, diskBulkSnapshot(t, cleanDB), diskBulkSnapshot(t, db))
}
