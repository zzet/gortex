//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/platform"
	"github.com/zzet/gortex/internal/query"
)

// Name searches in a linked worktree after an edited file changed again and
// its projection did not. The entry of the earlier edit stays registered. It
// must neither hide the newer content nor make every search refuse.

// heldSourceExtractor holds the first parse of source that contains marker
// until release is closed, so that parse misses the time limit of a save.
type heldSourceExtractor struct {
	parser.Extractor
	marker  []byte
	held    atomic.Bool
	release chan struct{}
}

func (e *heldSourceExtractor) Extract(path string, src []byte) (*parser.ExtractionResult, error) {
	if bytes.Contains(src, e.marker) && e.held.CompareAndSwap(false, true) {
		<-e.release
	}
	return e.Extractor.Extract(path, src)
}

func TestLinkedNameSearchOutlivesAnOutdatedEntry(t *testing.T) {
	type fixture struct {
		*realCheckoutMutationFixture
		ctx     context.Context
		path    string
		release func()
	}
	// writeOutside changes the edited file without Gortex and waits until the
	// worktree serves it.
	writeOutside := func(t *testing.T, f fixture, name string) {
		t.Helper()
		require.NoError(t, os.WriteFile(f.path, []byte("package repo\n\nfunc "+name+"() {}\n"), 0o644))
		checkout, found, err := f.store.Catalog().GetCheckout(f.ctx, f.checkoutID)
		require.NoError(t, err)
		require.True(t, found)
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			_, err := f.srv.lifecycle.ReconcileFamily(f.ctx, checkout.FamilyID)
			if !assert.NoError(c, err) {
				return
			}
			ticket, err := f.srv.lifecycle.RequestCheckoutRefresh(f.ctx, f.checkoutID, f.worktree)
			if assert.NoError(c, err) {
				assert.NoError(c, (<-ticket.Ticket.Done).Err)
			}
		}, 30*time.Second, 20*time.Millisecond, "the worktree never served its changed file")
	}
	for _, tc := range []struct {
		name, newest string
		change       func(t *testing.T, f fixture)
	}{
		{"later save not parsed in time", "LaterSave", func(t *testing.T, f fixture) {
			later := guardE2ECall(t, f.srv, f.ctx, 3, "edit_file", map[string]any{
				"path": "repo/edit.go", "old_string": "EarlierSave", "new_string": "LaterSave", "format": "json",
			})
			require.Equal(t, "build_deadline", lifecycleResultPayload(t, later)["file_reason"])
			// The parse of this save stays held, so its text cannot replace the entry.
			f.awaitMutation(t, f.worktree, later)
		}},
		{"changed outside", "OutsideChange", func(t *testing.T, f fixture) {
			writeOutside(t, f, "OutsideChange")
		}},
		{"worktree closed and opened again", "ReopenedWorktree", func(t *testing.T, f fixture) {
			require.NoError(t, platform.ReplaceFile(f.worktree, f.worktree+"-closed"))
			checkoutMutationGit(t, f.primary, "worktree", "prune")
			checkoutMutationGit(t, f.primary, "worktree", "add", f.worktree, "feature")
			writeOutside(t, f, "ReopenedWorktree")
			awaitCheckoutAdmission(t, f.srv, f.ctx, f.worktree, time.Now().Add(20*time.Second))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			linkedPendingEnv(t)
			held := &heldSourceExtractor{marker: []byte("LaterSave"), release: make(chan struct{})}
			f := fixture{release: sync.OnceFunc(func() { close(held.release) })}
			f.realCheckoutMutationFixture = newRealCheckoutMutationFixtureWithRegistry(t, func(registry *parser.Registry) {
				var found bool
				held.Extractor, found = registry.GetByLanguage("go")
				require.True(t, found)
				registry.Register(held)
			})
			t.Cleanup(f.release)
			f.path = filepath.Join(f.worktree, "edit.go")
			var cancel context.CancelFunc
			f.ctx, cancel = context.WithTimeout(WithSessionCWD(guardE2ESession(t, f.srv, "outdated-entry"), f.worktree), time.Minute)
			defer cancel()

			earlier := guardE2ECall(t, f.srv, f.ctx, 2, "edit_file", map[string]any{
				"path": "repo/edit.go", "old_string": "New", "new_string": "EarlierSave", "format": "json",
			})
			f.awaitMutation(t, f.worktree, earlier)
			entry := liveEntry(pendingFileProjections, f.path)
			require.NotNil(t, entry)
			tc.change(t, f)
			require.Same(t, entry, liveEntry(pendingFileProjections, f.path), "the outdated entry is no longer registered: this test proves nothing")

			search := func(id int, name string) string {
				t.Helper()
				// Debug output keeps a search on the index path, which binds entries.
				res := guardE2ECall(t, f.srv, f.ctx, id, "search_symbols", map[string]any{"query": name, "debug": true, "format": "json"})
				require.False(t, res.IsError, viewResultText(t, res))
				return viewResultText(t, res)
			}
			require.Contains(t, search(10, tc.newest), "repo/edit.go::"+tc.newest)
			require.NotContains(t, search(11, "EarlierSave"), "repo/edit.go::EarlierSave")
		})
	}
}

// A withdrawn working tree lacks what was written outside Gortex since. An
// answer that leaves an outdated entry's file to it must not claim to be exact.
func TestLinkedPendingNameSearchReportsAnOutdatedEntry(t *testing.T) {
	linkedPendingEnv(t)
	f, blocker := newBlockedLifecycleFixtureWithSetup(t, func(_ *indexer.CheckoutLifecycle, worktree string) {
		require.NoError(t, os.WriteFile(filepath.Join(worktree, "other.go"), []byte("package repo\n\nfunc OtherDirty() {}\n"), 0o644))
	})
	ctx, cancel := context.WithTimeout(WithSessionCWD(guardE2ESession(t, f.srv, "outdated-entry-other"), f.worktree), 30*time.Second)
	defer cancel()
	saved := guardE2ECall(t, f.srv, ctx, 2, "edit_file", map[string]any{
		"path": "repo/other.go", "old_string": "OtherDirty", "new_string": "OtherSaved", "format": "json",
	})
	f.awaitMutation(t, f.worktree, saved)
	other := filepath.Join(f.worktree, "other.go")
	require.NotNil(t, liveEntry(pendingFileProjections, other))

	edit := startBlockedLinkedEdit(t, f, blocker, "outdated-entry-pending")
	require.NoError(t, os.WriteFile(other, []byte("package repo\n\nfunc OtherOutside() {}\n"), 0o644))
	res := guardE2ECall(t, f.srv, edit.ctx, 10, "search_symbols", map[string]any{
		"query": "LifecycleBlocked", "debug": true, "format": "json",
	})
	require.False(t, res.IsError, viewResultText(t, res))
	require.Contains(t, viewResultText(t, res), linkedPendingID)
	rider := linkedPendingRider(t, res)
	require.Equal(t, "worktree:"+f.checkoutID, rider["actual_view"])
	require.Equal(t, false, rider["exact"])
	require.Equal(t, "pending", rider["graph_freshness"])
}

// The suspect entries of a search share one short allowance. Parsing the file
// of an outdated one can spend it, so entries whose bytes only have to be
// checked go first. Only a withdrawn working tree has to report the file.
func TestLinkedNameSearchChecksOutdatedEntriesLast(t *testing.T) {
	for _, tc := range []struct {
		kind     requestViewKindLabel
		deferred string
	}{
		{requestViewKindWorktree, ""},
		{requestViewKindWorktreePending, "external_write"},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			linkedPendingEnv(t)
			extractor := &pendingBudgetExtractor{
				base:    languages.NewGoExtractor(),
				entered: make(chan struct{}), release: make(chan struct{}), finished: make(chan struct{}),
			}
			registry := parser.NewRegistry()
			registry.Register(extractor)
			root, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			outdated, unchanged := filepath.Join(root, "a.go"), filepath.Join(root, "b.go")
			saved := []byte("package p\n\nfunc Saved() {}\n")
			require.NoError(t, os.WriteFile(outdated, saved, 0o600))
			require.NoError(t, os.WriteFile(unchanged, saved, 0o600))
			store := graph.New()
			idx := indexer.New(store, registry, config.Default().Index, zap.NewNop())
			t.Cleanup(idx.Close)
			_, err = idx.Index(root)
			require.NoError(t, err)
			srv := NewServer(query.NewEngine(store), store, idx, nil, zap.NewNop(), nil)
			for i, path := range []string{outdated, unchanged} {
				stamp, err := statDiskStamp(path)
				require.NoError(t, err)
				entry, err := projectFile(t.Context(), idx, path, saved, uint64(i+1), stamp)
				require.NoError(t, err)
				require.NoError(t, pendingFileProjections.publish(entry))
				pendingFileProjections.markSuspect(path)
			}
			require.NoError(t, os.WriteFile(outdated, []byte("package p\n\nfunc WrittenOutside() {}\n"), 0o600))
			extractor.hold.Store(true)
			t.Cleanup(func() {
				close(extractor.release)
				if !extractor.hold.Load() {
					<-extractor.finished
				}
			})

			ctx, err := srv.bindPendingSearch(withRequestView(t.Context(), &requestView{reader: store, viewRoot: root, kind: tc.kind}))
			require.NoError(t, err)
			require.False(t, extractor.hold.Load(), "the changed file must still get its try")
			layers := requestProjectionLayers(ctx)
			require.Len(t, layers, 1)
			require.Equal(t, []string{"b.go"}, layers[0].FilePaths())
			require.Equal(t, tc.deferred, requestDeferredProjectionFiles(ctx)["a.go"])
		})
	}
}
