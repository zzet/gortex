package resolver

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// spoolTempDir points os.TempDir at a new directory, so that a test sees only
// its own files.
func spoolTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, dir)
	}
	return dir
}

func spoolFiles(t *testing.T, dir string) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, "gortex-resolve-lsp-*"))
	require.NoError(t, err)
	return paths
}

// lspSpoolEndings are the ways a pass can end: each prepares a resolver whose
// ResolveAll ends that way, and tells whether questions are left (#2863).
var lspSpoolEndings = []struct {
	name    string
	left    bool
	prepare func(t *testing.T) (*Resolver, context.Context, error)
}{
	{"normal end", false, func(t *testing.T) (*Resolver, context.Context, error) {
		r, _ := lspSpoolResolver(graph.New())
		return r, t.Context(), nil
	}},
	{"time limit", true, func(t *testing.T) (*Resolver, context.Context, error) {
		r, helper := lspSpoolResolver(graph.New())
		clock := &switchedClock{t0: time.Now()}
		helper.clock, helper.flipAfter = clock, 1
		r.lspNow = clock.now
		return r, t.Context(), nil
	}},
	{"dropped write", true, func(t *testing.T) (*Resolver, context.Context, error) {
		r, _ := lspSpoolResolver(&refusingMemoryStore{
			Graph: graph.New(),
			refuseFunc: func(_ int, batch []graph.EdgeReindex) bool {
				return len(batch) > 0 && batch[0].Edge != nil && batch[0].Edge.Origin == graph.OriginLSPResolved
			},
		})
		return r, t.Context(), ErrReindexWriteRefused
	}},
	{"stop between two pages", true, func(t *testing.T) (*Resolver, context.Context, error) {
		r, _ := lspSpoolResolver(graph.New())
		return r, stopWithLSPQuestions{t.Context(), r}, context.Canceled
	}},
	{"stop during the questions", false, func(t *testing.T) (*Resolver, context.Context, error) {
		r, _ := lspSpoolResolver(graph.New())
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		r.OnComputeDone = cancel
		return r, ctx, context.Canceled
	}},
}

// stopWithLSPQuestions is canceled as soon as the database has a question.
type stopWithLSPQuestions struct {
	context.Context
	r *Resolver
}

func (c stopWithLSPQuestions) Err() error {
	if c.r.lspDeferredSpool != nil && c.r.lspDeferredSpool.count() > 0 {
		return context.Canceled
	}
	return c.Context.Err()
}

func lspSpoolResolver(store graph.Store) (*Resolver, *flippingLSPHelper) {
	nodes := []*graph.Node{
		{ID: "src/caller.ts", Kind: graph.KindFile, Name: "caller.ts", FilePath: "src/caller.ts", Language: "typescript"},
		{ID: "src/caller.ts::run", Kind: graph.KindFunction, Name: "run", FilePath: "src/caller.ts", StartLine: 1, EndLine: 9, Language: "typescript"},
		{ID: "src/target.ts::Target", Kind: graph.KindFunction, Name: "Target", FilePath: "src/target.ts", StartLine: 50, Language: "typescript"},
	}
	var edges []*graph.Edge
	for i, name := range []string{"Alpha", "Beta", "Gamma"} {
		edges = append(edges, &graph.Edge{From: "src/caller.ts::run", To: "unresolved::" + name, Kind: graph.EdgeCalls, FilePath: "src/caller.ts", Line: i + 2})
	}
	store.AddBatch(nodes, edges)
	helper := &flippingLSPHelper{defPath: "src/target.ts", defLine: 50}
	r := New(store)
	r.SetLSPHelper(helper)
	r.SetLSPResolvePassBudget(15 * time.Second)
	r.lspSpoolPageRows = 1
	return r, helper
}

func TestSinglePassLeavesNoLSPSpoolFiles(t *testing.T) {
	for _, ending := range lspSpoolEndings {
		t.Run(ending.name, func(t *testing.T) {
			dir := spoolTempDir(t)
			r, ctx, want := ending.prepare(t)
			r.SetSinglePass(true)
			seen := 0
			done := r.OnComputeDone
			r.OnComputeDone = func() {
				seen = len(spoolFiles(t, dir))
				if done != nil {
					done()
				}
			}

			_, err := r.ResolveAllContext(ctx)

			require.ErrorIs(t, err, want)
			if !ending.left { // the next test shows the files of the other endings
				require.NotZero(t, seen, "the pass must have made a temporary database")
			}
			assert.Empty(t, spoolFiles(t, dir))
			assert.Nil(t, r.lspDeferredSpool)
		})
	}
}

// A repository's own resolver keeps the questions that are left for its next
// pass, until it is closed.
func TestResolverCloseDeletesLSPSpoolFiles(t *testing.T) {
	for _, ending := range lspSpoolEndings {
		t.Run(ending.name, func(t *testing.T) {
			dir := spoolTempDir(t)
			r, ctx, want := ending.prepare(t)

			_, err := r.ResolveAllContext(ctx)

			require.ErrorIs(t, err, want)
			assert.Equal(t, ending.left, len(spoolFiles(t, dir)) > 0)
			r.Close()
			assert.Empty(t, spoolFiles(t, dir))
			r.Close()

			// The links that have no target yet are still looked up later.
			r.OnComputeDone, r.lspNow = nil, nil
			if store, ok := r.graph.(*refusingMemoryStore); ok {
				store.refuseFunc = nil
			}
			_, err = r.ResolveAllContext(t.Context())
			require.NoError(t, err)
			for _, edge := range r.graph.GetOutEdges("src/caller.ts::run") {
				assert.Equal(t, "src/target.ts::Target", edge.To)
			}
			assert.Empty(t, spoolFiles(t, dir))
		})
	}
}

const holdLSPSpoolEnv = "GORTEX_TEST_HOLD_LSP_SPOOL"

// TestHoldLSPSpool is the other process of TestRemoveStaleLSPSpools: it uses a
// temporary database until it is killed.
func TestHoldLSPSpool(t *testing.T) {
	if os.Getenv(holdLSPSpoolEnv) == "" {
		t.Skip("only runs as a child process")
	}
	spool, err := newDeferredLSPSpool()
	require.NoError(t, err)
	fmt.Println("holding " + spool.path)
	time.Sleep(time.Minute)
	spool.close()
}

func TestRemoveStaleLSPSpools(t *testing.T) {
	dir := spoolTempDir(t)
	age := func(path string, by time.Duration) {
		t.Helper()
		at := time.Now().Add(-by)
		require.NoError(t, os.Chtimes(path, at, at))
	}
	write := func(name string, content []byte, by time.Duration) string {
		t.Helper()
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, content, 0o600))
		age(path, by)
		return path
	}

	child := exec.Command(os.Args[0], "-test.run=^TestHoldLSPSpool$")
	child.Env = append(os.Environ(), holdLSPSpoolEnv+"=1")
	out, err := child.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, child.Start())
	kill := sync.OnceFunc(func() {
		_ = child.Process.Kill()
		_ = child.Wait()
	})
	t.Cleanup(kill)
	var held string
	for lines := bufio.NewScanner(out); held == "" && lines.Scan(); {
		held, _ = strings.CutPrefix(lines.Text(), "holding ")
		if !filepath.IsAbs(held) {
			held = ""
		}
	}
	require.NotEmpty(t, held, "the child process must have made a database")
	age(held, 48*time.Hour)

	own, err := newDeferredLSPSpool()
	require.NoError(t, err)
	t.Cleanup(own.close)
	age(own.path, 48*time.Hour)

	empty := write("gortex-resolve-lsp-1.sqlite", nil, 48*time.Hour)
	fresh := write("gortex-resolve-lsp-2.sqlite", nil, 0)
	other := write("gortex-resolve-lsp-3.sqlite", []byte("not a database"), 48*time.Hour)
	foreign := write("notes.sqlite", nil, 48*time.Hour)

	RemoveStaleLSPSpools(dir, nil)

	assert.NoFileExists(t, empty)
	for _, path := range []string{held, held + "-wal", own.path, own.path + "-wal", fresh, other, foreign} {
		assert.FileExists(t, path)
	}
	require.NoError(t, own.append([]deferredLSPEdge{{
		edge:   &graph.Edge{From: "a.ts::run", To: "unresolved::Target", Kind: graph.EdgeCalls, FilePath: "a.ts", Line: 1},
		target: "Target",
	}}), "a database in use must keep working")
	assert.Equal(t, 1, own.count())

	kill()
	assert.FileExists(t, held, "a killed process leaves its files")
	RemoveStaleLSPSpools(dir, nil)

	for _, suffix := range []string{"", "-wal", "-shm"} {
		assert.NoFileExists(t, held+suffix)
	}
	assert.FileExists(t, own.path)
}
