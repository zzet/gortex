//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/gortexhq/fswatcher/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/gitcmd"
	"github.com/zzet/gortex/internal/graph"
)

func TestRepoHeadAndDirtyDoesNotRefreshLinkedWorktreeIndex(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available in PATH")
	}

	parent := t.TempDir()
	mainRoot := filepath.Join(parent, "main")
	worktreeRoot := filepath.Join(parent, "worktree")
	require.NoError(t, os.Mkdir(mainRoot, 0o755))
	runGit(t, mainRoot, "init", "-q", "-b", "main")
	runGit(t, mainRoot, "config", "user.email", "test@example.invalid")
	runGit(t, mainRoot, "config", "user.name", "Test")
	runGit(t, mainRoot, "config", "commit.gpgsign", "false")

	trackedPath := filepath.Join(mainRoot, "tracked.go")
	require.NoError(t, os.WriteFile(trackedPath, []byte("package fixture\n"), 0o644))
	runGit(t, mainRoot, "add", "tracked.go")
	runGit(t, mainRoot, "commit", "-q", "-m", "initial")
	runGit(t, mainRoot, "worktree", "add", "-q", "-b", "linked", worktreeRoot)

	ctx := context.Background()
	wantHead, err := gitcmd.Output(ctx, worktreeRoot, "rev-parse", "HEAD")
	require.NoError(t, err)
	gitDir, err := gitcmd.Output(ctx, worktreeRoot, "rev-parse", "--absolute-git-dir")
	require.NoError(t, err)
	indexPath := filepath.Join(gitDir, "index")
	indexBefore, err := os.ReadFile(indexPath)
	require.NoError(t, err)

	// Changing only the working file's timestamp makes ordinary git status
	// refresh the cached stat entry in the linked worktree's private index.
	// Gortex must still report the tree clean without performing that write.
	worktreeFile := filepath.Join(worktreeRoot, "tracked.go")
	future := time.Now().Add(24 * time.Hour).Truncate(time.Second)
	require.NoError(t, os.Chtimes(worktreeFile, future, future))

	gotHead, dirty := repoHeadAndDirty(worktreeRoot)
	require.Equal(t, wantHead, gotHead)
	require.False(t, dirty, "an mtime-only change must remain clean")
	requireIndexBytesEqual(t, indexPath, indexBefore)

	// A real content change must be observed without turning the read-only
	// freshness probe into an index writer either.
	require.NoError(t, os.WriteFile(worktreeFile, []byte("package fixture\n\nfunc Changed() {}\n"), 0o644))
	gotHead, dirty = repoHeadAndDirty(worktreeRoot)
	require.Equal(t, wantHead, gotHead)
	require.True(t, dirty, "a content change must be reported dirty")
	requireIndexBytesEqual(t, indexPath, indexBefore)
}

func requireIndexBytesEqual(t *testing.T, indexPath string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(indexPath)
	require.NoError(t, err)
	require.Truef(t, bytes.Equal(want, got),
		"read-only Git probe rewrote %s: before_sha256=%s after_sha256=%s",
		indexPath, sha256String(want), sha256String(got))
}

func sha256String(content []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(content))
}

// probeFileCheckout is a clean checkout with one committed file in its root
// and one in a subdirectory.
func probeFileCheckout(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available in PATH")
	}
	root := canonicalTempRoot(t)
	require.NoError(t, os.Mkdir(filepath.Join(root, "sub"), 0o755))
	for _, name := range []string{"tracked.go", filepath.Join("sub", "tracked.go")} {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte("package fixture\n"), 0o644))
	}
	runGit(t, root, "init", "-q", "-b", "main")
	runGit(t, root, "config", "user.email", "test@example.invalid")
	runGit(t, root, "config", "user.name", "Test")
	runGit(t, root, "config", "commit.gpgsign", "false")
	runGit(t, root, "add", ".")
	runGit(t, root, "commit", "-q", "-m", "initial")
	return root
}

// The file watcher's probe file leaves a clean checkout clean for both readers
// of git status. A real change beside it still counts, and so does everything
// that only looks like the probe file.
func TestWatcherProbeFileIsNoUncommittedChange(t *testing.T) {
	probe := nextProbeBase(0)
	foreign := fmt.Sprintf("%s%d-1700000000000000000-1-0", probeMarker, os.Getpid()+1)
	for _, tc := range []struct {
		name    string
		files   map[string]string
		stage   bool
		changed bool
	}{
		{name: "probe file", files: map[string]string{probe: ""}},
		{name: "two probe files", files: map[string]string{probe: "", nextProbeBase(1): ""}},
		{name: "probe file and a changed file", files: map[string]string{probe: "", "tracked.go": "package fixture\n\nfunc Changed() {}\n"}, changed: true},
		{name: "probe file and a new file", files: map[string]string{probe: "", "new.go": "package fixture\n"}, changed: true},
		{name: "staged file of that name", files: map[string]string{probe: ""}, stage: true, changed: true},
		{name: "file of that name in a subdirectory", files: map[string]string{"sub/" + probe: ""}, changed: true},
		{name: "directory of that name", files: map[string]string{probe + "/new.go": "package fixture\n"}, changed: true},
		{name: "longer name", files: map[string]string{"notes" + probe: ""}, changed: true},
		{name: "source suffix", files: map[string]string{probe + ".go": "package fixture\n"}, changed: true},
		{name: "another process", files: map[string]string{foreign: ""}},
		{name: "nonempty lookalike", files: map[string]string{foreign: "user data"}, changed: true},
		{name: "malformed marker", files: map[string]string{probeMarker + "123-456-789": ""}, changed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := probeFileCheckout(t)
			requireCheckoutChanged(t, root, false)
			for name, content := range tc.files {
				path := filepath.Join(root, filepath.FromSlash(name))
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
			}
			if tc.stage {
				runGit(t, root, "add", ".")
			}
			requireCheckoutChanged(t, root, tc.changed)
		})
	}
}

// requireCheckoutChanged asks both readers of git status whether root has
// uncommitted changes.
func requireCheckoutChanged(t *testing.T, root string, want bool) {
	t.Helper()
	head, err := gitcmd.Output(t.Context(), root, "rev-parse", "HEAD")
	require.NoError(t, err)

	sha, dirty := repoHeadAndDirty(root)
	assert.Equal(t, head, sha)
	assert.Equal(t, want, dirty, "the index's freshness stamp")

	sha, clean, proved := claimedBaseWorkingTreeState(t.Context(), root)
	assert.Equal(t, head, sha)
	assert.True(t, proved, "the claimed base could not read git status")
	assert.Equal(t, want, !clean, "the claimed base")
}

// Both readers are asked at the moment that matters: after a starting watcher
// has written its probe file and before it removes it.
func TestCheckoutStaysCleanWhileTheWatcherStarts(t *testing.T) {
	root := probeFileCheckout(t)
	idx := newTestIndexer(graph.New())
	idx.SetRootPath(root)
	w, err := NewWatcher(idx, config.WatchConfig{Enabled: false, DebounceMs: 10}, zap.NewNop())
	require.NoError(t, err)
	w.startupBarrierMode = startupBarrierProbeConfirm

	var backend *controllableBackend
	w.newBackendWithReady = func(ready chan struct{}, _ ...fswatcher.WatcherOpt) (fswatcher.Watcher, error) {
		backend = newControllableBackend(func(ctx context.Context) error {
			close(ready)
			<-ctx.Done()
			return ctx.Err()
		})
		return backend, nil
	}
	asked := false
	w.confirmProbeWritten = func(probe string) {
		if !asked {
			asked = true
			status, err := gitcmd.Output(t.Context(), root, "--no-optional-locks", "status", "--porcelain")
			assert.NoError(t, err)
			assert.Equal(t, "?? "+filepath.Base(probe), status, "git has to list the probe file here")
			requireCheckoutChanged(t, root, false)
		}
		backend.events <- fswatcher.WatchEvent{Path: probe, Types: []fswatcher.EventType{fswatcher.EventCreate}}
	}

	require.NoError(t, w.Start([]string{root}))
	t.Cleanup(func() { _ = w.Stop() })
	assert.True(t, asked, "the watcher wrote no probe file")
	assert.Equal(t, WatchModeLive, w.WatchStatus().Mode)
}
