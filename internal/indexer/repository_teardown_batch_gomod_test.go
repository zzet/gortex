//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
)

// The warmup's deferred go.mod drain snapshots the registered repositories
// before it writes their dependency nodes. A repository untracked after that
// snapshot must not get its dependency nodes back from the drain.
func TestDeferredGoModDrainSkipsRepositoryUntrackedInBatch(t *testing.T) {
	f := newLifecycleFixture(t)
	t.Cleanup(f.close)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	entries := goModUntrackRepos(t, f)
	var untrackElapsed time.Duration
	afterDeferredGoModSnapshot = func() {
		preview, err := f.lc.PreviewUntrack(ctx, entries["a"].Path)
		require.NoError(t, err)
		start := time.Now()
		_, err = f.lc.ApplyConfirmedUntrack(ctx, preview)
		untrackElapsed = time.Since(start)
		require.NoError(t, err)
		require.Empty(t, f.store.GetRepoNodes("a"))
	}
	t.Cleanup(func() { afterDeferredGoModSnapshot = nil })

	f.mi.BeginParallelBatch()
	defer f.mi.ResetBatch()
	require.NoError(t, f.mi.RunRepositoryTopologyBatch(ctx, func(batchCtx context.Context) error {
		for _, name := range []string{"a", "b"} {
			if _, err := f.mi.TrackRepoCtx(batchCtx, entries[name]); err != nil {
				return err
			}
		}
		f.mi.RunDeferredGoModAll()
		return nil
	}))
	t.Logf("untrack inside the warmup go.mod drain took %s", untrackElapsed)

	require.Nil(t, f.mi.GetMetadata("a"))
	for _, node := range f.store.GetRepoNodes("a") {
		t.Errorf("untracked repository a has node %s (%s) after the drain", node.ID, node.Kind)
	}
	var bDep bool
	for _, node := range f.store.GetRepoNodes("b") {
		bDep = bDep || strings.Contains(node.ID, "github.com/foo/bdep")
	}
	require.True(t, bDep, "the drain still materializes b's dependency")
}

func goModUntrackRepos(t *testing.T, f *lifecycleFixture) map[string]config.RepoEntry {
	t.Helper()
	entries := map[string]config.RepoEntry{}
	for _, name := range []string{"a", "b"} {
		root := filepath.Join(f.dir, name)
		require.NoError(t, os.Mkdir(root, 0o700))
		writeFile(t, filepath.Join(root, "go.mod"),
			"module example.com/"+name+"\n\ngo 1.21\n\nrequire github.com/foo/"+name+"dep v1.0.0\n")
		writeFile(t, filepath.Join(root, name+".go"), "package "+name+"\n\nfunc F() {}\n")
		entries[name] = config.RepoEntry{Path: root, Name: name}
	}
	return entries
}

// After the warmup batch ends, warmup stays in deferred-resolve mode and runs
// the go.mod drain again before resolving. An untrack landing while that drain
// is about to write a repository's dependency nodes must not leave them behind:
// the drain step owns the repository's lane, so the untrack runs after it.
func TestDeferredGoModDrainOutsideBatchOrdersAgainstUntrack(t *testing.T) {
	f := newLifecycleFixture(t)
	t.Cleanup(f.close)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	entries := goModUntrackRepos(t, f)

	f.mi.BeginParallelBatch()
	defer f.mi.ResetBatch()
	for _, name := range []string{"a", "b"} {
		_, err := f.mi.TrackRepoCtx(ctx, entries[name])
		require.NoError(t, err)
	}
	preview, err := f.lc.PreviewUntrack(ctx, entries["a"].Path)
	require.NoError(t, err)

	var untrackErr error
	untrackDone := make(chan struct{})
	beforeDeferredGoModWrite = func(prefix string) {
		if prefix != "a" {
			// The untrack's purge refuses when any payload input moved since
			// it planned, so another repository's drain write landing in that
			// window would refuse it for a reason unrelated to this ordering.
			// Hold later repositories until the untrack has finished.
			select {
			case <-untrackDone:
			case <-ctx.Done():
			}
			return
		}
		go func() {
			defer close(untrackDone)
			_, untrackErr = f.lc.ApplyConfirmedUntrack(ctx, preview)
		}()
		// Give the untrack every chance to run before the write. It must wait
		// for this step instead of purging underneath it.
		select {
		case <-untrackDone:
		case <-time.After(500 * time.Millisecond):
		}
	}
	t.Cleanup(func() { beforeDeferredGoModWrite = nil })

	f.mi.RunDeferredGoModAll()
	<-untrackDone
	require.NoError(t, untrackErr)

	require.Nil(t, f.mi.GetMetadata("a"))
	for _, node := range f.store.GetRepoNodes("a") {
		t.Errorf("untracked repository a has node %s (%s) after the drain", node.ID, node.Kind)
	}
}

// RetryStartupResolve holds the batch gate's write side for its whole pass,
// and its master resolve runs the deferred go.mod drain inside that hold. Each
// repository's drain step must take only its lane: taking batch admission
// would wait on the retry's own write side forever. A lane reserved for an
// untrack is skipped, and the untrack purges after the retry releases the gate.
func TestRetryStartupResolveDrainsGoModUnderItsGateHold(t *testing.T) {
	// A regressed retry stays wedged holding the gate and the process-wide
	// reachability topology writer, with no way to interrupt it. Later cases
	// would wait on that writer, and closing the fixture would wait on the
	// gate, so a wedge skips both instead of hanging until the test timeout.
	wedged := false
	for _, tc := range []struct {
		name    string
		untrack bool
	}{
		{name: "drains every repository"},
		{name: "skips lane reserved for untrack", untrack: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if wedged {
				t.Skip("an earlier case left a startup resolve retry wedged")
			}
			f := newLifecycleFixture(t)
			t.Cleanup(func() {
				if !wedged {
					f.close()
				}
			})
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			entries := goModUntrackRepos(t, f)

			f.mi.BeginParallelBatch()
			defer func() {
				if !wedged {
					f.mi.ResetBatch()
				}
			}()
			for _, name := range []string{"a", "b"} {
				_, err := f.mi.TrackRepoCtx(ctx, entries[name])
				require.NoError(t, err)
				require.False(t, hasGoModDependency(f, name), "%s's go.mod drain must still be pending", name)
			}

			var drained []string
			beforeDeferredGoModWrite = func(prefix string) { drained = append(drained, prefix) }
			t.Cleanup(func() { beforeDeferredGoModWrite = nil })
			var untrackErr error
			untrackDone := make(chan struct{})
			if tc.untrack {
				preview, err := f.lc.PreviewUntrack(ctx, entries["a"].Path)
				require.NoError(t, err)
				afterDeferredGoModSnapshot = func() {
					go func() {
						defer close(untrackDone)
						_, untrackErr = f.lc.ApplyConfirmedUntrack(ctx, preview)
					}()
					// The reservation takes no gate, so it lands while the
					// retry holds the write side; the purge then waits for it.
					// This runs on the retry's goroutine: report, don't FailNow.
					c := f.mi.existingRepositoryMutationCoordinator("a")
					for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
						c.mu.Lock()
						reserved := c.untrackAdmission != nil
						c.mu.Unlock()
						if reserved {
							return
						}
						if time.Now().After(deadline) {
							t.Error("untrack did not reserve a's lane")
							return
						}
					}
				}
				t.Cleanup(func() { afterDeferredGoModSnapshot = nil })
			} else {
				close(untrackDone)
			}

			retried := make(chan error, 1)
			go func() { retried <- f.mi.RetryStartupResolve(ctx, true) }()
			select {
			case err := <-retried:
				require.NoError(t, err)
			case <-time.After(20 * time.Second):
				wedged = true
				t.Fatal("startup resolve retry deadlocked on its own batch gate hold in the go.mod drain")
			}
			select {
			case <-untrackDone:
			case <-ctx.Done():
				t.Fatal("untrack did not finish after the startup resolve retry released the gate")
			}
			require.NoError(t, untrackErr)

			require.True(t, hasGoModDependency(f, "b"), "the retry drains b's go.mod")
			if !tc.untrack {
				require.Equal(t, []string{"a", "b"}, drained)
				require.True(t, hasGoModDependency(f, "a"), "the retry drains a's go.mod")
				return
			}
			require.Equal(t, []string{"b"}, drained, "the retry must skip the lane reserved for the untrack")
			require.Nil(t, f.mi.GetMetadata("a"))
			for _, node := range f.store.GetRepoNodes("a") {
				t.Errorf("untracked repository a has node %s (%s) after the retry", node.ID, node.Kind)
			}
		})
	}
}

func hasGoModDependency(f *lifecycleFixture, name string) bool {
	for _, node := range f.store.GetRepoNodes(name) {
		if strings.Contains(node.ID, "github.com/foo/"+name+"dep") {
			return true
		}
	}
	return false
}
