package mcp

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
)

type publicationIntentWatcher struct {
	watcherHistory
	store     *store_sqlite.Store
	tickets   map[string]*indexer.MutationTicket
	protected atomic.Bool
	reject    bool
}

func (w *publicationIntentWatcher) EnqueueToolMutation(_ context.Context, path string) (*indexer.MutationTicket, error) {
	w.protected.Store(w.store.WriteWanted())
	if w.reject {
		return nil, nil
	}
	return w.tickets[path], nil
}

func (w *publicationIntentWatcher) EnqueueFileMutations(_ context.Context, paths []string) (map[string]*indexer.MutationTicket, error) {
	w.protected.Store(w.store.WriteWanted())
	return w.tickets, nil
}

func primaryPublicationIntentFixture(t *testing.T, releasePermit <-chan struct{}, paths ...string) (context.Context, context.CancelFunc, *sourceMutationWriteIntent, *publicationIntentWatcher, <-chan struct{}, func()) {
	t.Helper()
	t.Setenv("GORTEX_SQLITE_LAZY_INDEXES", "off")
	t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_MB", "0")
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "intent.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	ctx, cancel := context.WithCancel(t.Context())
	released := make(chan struct{}, 1)
	intent := &sourceMutationWriteIntent{announce: func() func() {
		release := store.AnnounceWrite()
		return sync.OnceFunc(func() {
			release()
			select {
			case released <- struct{}{}:
			default:
			}
			if releasePermit != nil {
				<-releasePermit
			}
		})
	}}
	intent.release = intent.announce()
	ctx = context.WithValue(ctx, sourceMutationWriteIntentKey{}, intent)
	w := &publicationIntentWatcher{store: store, tickets: make(map[string]*indexer.MutationTicket)}
	var results []chan indexer.MutationResult
	for i, path := range paths {
		result := make(chan indexer.MutationResult, 1)
		results = append(results, result)
		w.tickets[path] = &indexer.MutationTicket{Path: path, Generation: uint64(i + 1), Done: result}
	}
	complete := sync.OnceFunc(func() {
		for i, result := range results {
			result <- indexer.MutationResult{RequestedGeneration: uint64(i + 1), AppliedGeneration: uint64(i + 1), Reindexed: true}
			close(result)
		}
	})
	t.Cleanup(cancel)
	return ctx, cancel, intent, w, released, complete
}

func awaitPrimaryPublicationIntentRelease(t *testing.T, released <-chan struct{}) {
	t.Helper()
	select {
	case <-released:
	case <-time.After(2 * time.Second):
		t.Fatal("pending publication retained the ordinary write intent")
	}
}

func joinPrimaryPublicationWait(t *testing.T, done <-chan struct{}) bool {
	t.Helper()
	select {
	case <-done:
		return true
	case <-time.After(5 * time.Second):
		t.Error("publication wait did not finish during cleanup")
		return false
	}
}
