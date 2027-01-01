package goanalysis

import (
	"context"
	"io/fs"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/semantic"
)

// readAheadFixture is a module with files a whole-module load reads (test
// files and a nested module its build includes among them) and files it does
// not.
func readAheadFixture(t *testing.T) (root string, read []string) {
	t.Helper()
	root = resolvedTempDir(t)
	writeFile(t, root, "go.mod", "module example.com/ahead\n\ngo 1.21\n\n"+
		"require example.com/dep v0.0.0\n\nreplace example.com/dep => ./third/dep\n")
	read = []string{"a.go", "a_test.go", "pkg/b.go", "third/dep/dep.go"}
	for _, rel := range append([]string{"testdata/t.go", "pkg/_skipped.go", ".cache/c.go", "other/o.go"}, read...) {
		writeFile(t, root, rel, "package p\n")
	}
	writeFile(t, root, "pkg/notes.txt", "not Go\n")
	writeGoMod(t, filepath.Join(root, "third/dep"), "example.com/dep")
	writeGoMod(t, filepath.Join(root, "other"), "example.com/other")
	return root, read
}

func TestReadAheadCoversTheFilesAWholeModuleLoadLists(t *testing.T) {
	root, want := readAheadFixture(t)
	roots := moduleSourceRoots(context.Background(), root)
	var got []string
	for _, dir := range roots {
		walkModuleGoFiles(dir, func(abs string, _ fs.DirEntry) error {
			got = append(got, relativePath(abs, root))
			return nil
		})
	}
	require.ElementsMatch(t, want, got)
	require.EqualValues(t, len(want), readAheadSources(context.Background(), roots, make(chan struct{}, 2)))

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	require.Zero(t, readAheadSources(canceled, roots, make(chan struct{}, 2)), "a canceled pass must read nothing more")
}

// Checkouts building at once share the slots, so a pass that finds them all
// taken reads nothing until one is free, and cancellation still ends it.
func TestReadAheadWaitsForASharedSlot(t *testing.T) {
	root, want := readAheadFixture(t)
	roots := moduleSourceRoots(context.Background(), root)
	slots := make(chan struct{}, 1)
	slots <- struct{}{}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	require.Zero(t, readAheadSources(ctx, roots, slots))

	<-slots
	require.EqualValues(t, len(want), readAheadSources(context.Background(), roots, slots))
	require.Empty(t, slots, "every slot must be given back")
}

func TestCommittedPassesReadAheadInTheBackgroundSlots(t *testing.T) {
	committed := semantic.WithCheckoutCompilerScope(context.Background(), semantic.CheckoutCompilerScope{Committed: true})
	background, interactive := sourceReadSlots(committed), sourceReadSlots(context.Background())
	require.NotEqual(t, background, interactive)
	require.Equal(t, min(maxSourceReaders, backgroundBuildParallelism()), cap(background))
	require.Equal(t, background, sourceReadSlots(committed), "the slots are shared, not made per pass")
}

// The read-ahead exists to keep the slow first opens out of the heavy
// admission: a pass that cannot get the admission must already have done it.
func TestWholeModulePassReadsAheadBeforeTheAdmission(t *testing.T) {
	root, _ := readAheadFixture(t)
	core, logs := observer.New(zapcore.InfoLevel)
	p := NewProvider(ModeTypeCheck, false, zap.New(core))
	release, err := p.acquireHeavy(context.Background(), true)
	require.NoError(t, err)
	defer release()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := p.EnrichRepoContext(ctx, graph.New(), "", root, nil)
		done <- err
	}()
	require.Eventually(t, func() bool {
		return logs.FilterMessage("go-types: module sources read ahead").Len() == 1
	}, 30*time.Second, 5*time.Millisecond)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	require.Zero(t, logs.FilterMessage("go-types: package load starting").Len())
}
