//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zeebo/blake3"

	"github.com/zzet/gortex/internal/graph"
)

// This is the exact 118501-byte source target from the retained acceptance
// fixture (bdbcdf6), copied as inert test data; no historical checkout is read.
func TestCleanLinkedPersistedSourceRepresentativeFile(t *testing.T) {
	selectedProjectionRegistry(t)
	raw, err := os.ReadFile(filepath.Join("testdata", "linked-source-store.go.txt"))
	require.NoError(t, err)
	require.Len(t, raw, 118501)
	f := newCleanLinkedSourceFixtureWithSource(t, raw, "Open")
	for i, root := range f.roots {
		path := filepath.Join(root, "main.go")
		beforeStamp, err := os.Stat(path)
		require.NoError(t, err)
		result := f.call(t, root, 400+i)
		after, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, sha256.Sum256(raw), sha256.Sum256(after))
		afterStamp, err := os.Stat(path)
		require.NoError(t, err)
		require.True(t, os.SameFile(beforeStamp, afterStamp))
		require.Equal(t, beforeStamp.ModTime(), afterStamp.ModTime())
		if i > 0 {
			meta, ok := f.observed["selected_file_meta"].(graph.FileMetaRow)
			require.True(t, ok)
			sum := blake3.Sum256(raw)
			require.Equal(t, hex.EncodeToString(sum[:]), meta.ContentHash)
			require.Equal(t, len(raw), meta.Size)
			require.Equal(t, "repo/main.go", f.observed["selected_node_file"])
			require.Equal(t, f.ids[i].CheckoutID, resultFreshness(t, result)["checkout_id"])
			require.Equal(t, f.ids[i].Incarnation, resultFreshness(t, result)["checkout_incarnation"])
		}
		encoded, err := json.Marshal(f.observed)
		require.NoError(t, err)
		t.Logf("ACTUAL_CLEAN_SOURCE_READ root=%s bytes=%d sha256=%x observation=%s response=%s", root, len(raw), sha256.Sum256(after), encoded, resultText(result))
		require.False(t, result.IsError, resultText(result))
		body := extractTextResult(t, result)
		require.Contains(t, body["source"], "func Open(", "clean persisted source did not return actual target: %s", resultText(result))
	}
}

func TestCleanLinkedPersistedSourceRegisteredReads(t *testing.T) {
	selectedProjectionRegistry(t)
	f := newCleanLinkedSourceFixture(t)
	for i, root := range f.roots {
		before, err := os.ReadFile(filepath.Join(root, "main.go"))
		require.NoError(t, err)
		result := f.call(t, root, 100+i)
		require.False(t, result.IsError, resultText(result))
		body := extractTextResult(t, result)
		require.Contains(t, body["source"], `return "clean"`, "clean persisted checkout returned no actual source: %s", resultText(result))
		if i > 0 {
			require.Equal(t, f.ids[i].CheckoutID, resultFreshness(t, result)["checkout_id"])
		}
		after, err := os.ReadFile(filepath.Join(root, "main.go"))
		require.NoError(t, err)
		require.Equal(t, sha256.Sum256(before), sha256.Sum256(after))
	}
}

func TestCleanLinkedPersistedSourceBudgetIsNotPhysicalWrite(t *testing.T) {
	selectedProjectionRegistry(t)
	f := newCleanLinkedSourceFixture(t)
	f.extractor.hold.Store(true)
	release := sync.OnceFunc(func() { close(f.extractor.release) })
	t.Cleanup(release)
	primary := f.call(t, f.roots[0], 201)
	require.Contains(t, extractTextResult(t, primary)["source"], `return "clean"`)
	require.True(t, f.extractor.hold.Load(), "canonical matching read unnecessarily extracted")
	path := filepath.Join(f.roots[1], "main.go")
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	stamp, err := os.Stat(path)
	require.NoError(t, err)
	// Unknown selected proof retains the existing bounded physical projection.
	// Its budget expiry reports pending without inventing a physical write.
	result := f.call(t, f.roots[1], 202, true)
	select {
	case <-f.extractor.entered:
	default:
		t.Fatal("routed source did not enter actual held extractor")
	}
	require.NotContains(t, resultText(result), `return \"clean\"`, "expired projection must not claim source")
	require.Contains(t, resultText(result), "pending")
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	afterStamp, err := os.Stat(path)
	require.NoError(t, err)
	require.True(t, os.SameFile(stamp, afterStamp))
	require.Equal(t, stamp.ModTime(), afterStamp.ModTime())
	require.Equal(t, sha256.Sum256(before), sha256.Sum256(after))
	release()
	select {
	case <-f.extractor.finished:
	case <-time.After(time.Second):
		t.Fatal("held extraction did not join")
	}
	t.Log("ACTUAL_UNSUPPORTED_SELECTED_PROOF_FALLBACK: held_extractor_entered=true pending_no_source=true file_hash_inode_mtime_unchanged=true extraction_joined=true")
}

func TestCleanLinkedPersistedSourceMatchedReceiptAvoidsHeldExtractor(t *testing.T) {
	selectedProjectionRegistry(t)
	f := newCleanLinkedSourceFixture(t)
	f.extractor.hold.Store(true)
	release := sync.OnceFunc(func() { close(f.extractor.release) })
	t.Cleanup(release)
	for i, root := range f.roots {
		result := f.call(t, root, 500+i)
		require.Contains(t, extractTextResult(t, result)["source"], `return "clean"`)
		require.True(t, f.extractor.hold.Load(), "matching indexed bytes were parsed again")
	}
}

func TestCleanLinkedPersistedSourceRealWriteNeverServesOldBytes(t *testing.T) {
	selectedProjectionRegistry(t)
	f := newCleanLinkedSourceFixture(t)
	path := filepath.Join(f.roots[1], "main.go")
	require.NoError(t, os.WriteFile(path, []byte("package sample\n\nfunc Target() string { return \"changed\" }\n"), 0o644))
	result := f.call(t, f.roots[1], 301)
	body := extractTextResult(t, result)
	if source, ok := body["source"].(string); ok {
		require.Contains(t, source, `return "changed"`)
		require.NotContains(t, source, `return "clean"`)
	} else {
		require.Contains(t, resultText(result), "pending", "a true write may refuse but never certify old bytes")
	}
}

// A normal read builds the linked checkout's pending owner, and the checkout
// then publishes the same bytes. While a second reader is inside verified reuse
// of that owner, a peer read either performs the checked retirement of the
// unchanged bytes or, after a physical write, builds a new owner. The second
// reader must keep serving the owned bytes in the first case and must never
// serve them in the second.
func TestCleanLinkedPersistedSourceOwnerRetirementAndPhysicalChange(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write bool
	}{
		{name: "checked_peer_retirement"},
		{name: "physical_replacement", write: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selectedProjectionRegistry(t)
			t.Setenv("GORTEX_QUERY_LOG_DISABLE", "1")
			f := newCleanLinkedSourceFixture(t)
			root := f.roots[1]
			path := filepath.Join(root, "main.go")
			const owned = "package sample\n\nfunc Target() string { return \"owned\" }\n"
			const replacement = "package sample\n\nfunc Target() string { return \"replacement\" }\n"
			require.NoError(t, os.WriteFile(path, []byte(owned), 0o644))

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			reader := f.session(t, ctx, root, "linked-owner-selected")
			peer := f.session(t, ctx, root, "linked-owner-peer")

			seed := f.readSource(t, peer, 2)
			require.False(t, seed.IsError, resultText(seed))
			require.Contains(t, extractTextResult(t, seed)["source"], `return "owned"`)
			owner := liveEntry(pendingFileProjections, path)
			require.NotNil(t, owner, "a normal linked read must retain its own pending projection")
			require.Equal(t, blake3.Sum256([]byte(owned)), owner.rawHash)
			require.Zero(t, owner.commitSeq, "the owner must have been built by a read")
			require.Zero(t, owner.sourceCommitSeq)

			refresh, err := f.srv.lifecycle.RequestCheckoutRefresh(ctx, f.ids[1].CheckoutID, root)
			require.NoError(t, err)
			require.Equal(t, f.ids[1].Incarnation, refresh.Incarnation)
			select {
			case completion, ok := <-refresh.Ticket.Done:
				require.True(t, ok)
				require.NoError(t, completion.Err)
				require.True(t, completion.Reindexed)
				require.Positive(t, completion.AppliedGeneration)
			case <-ctx.Done():
				t.Fatal("linked checkout did not publish the owned bytes")
			}
			require.Same(t, owner, liveEntry(pendingFileProjections, path), "route publication must leave the read-built owner in place")
			require.False(t, owner.checkedRetired.Load())
			stamp, err := statDiskStamp(path)
			require.NoError(t, err)

			observed := false
			reader = context.WithValue(reader, checkedProjectionReadObserverKey{}, checkedProjectionReadObserver(func(build context.Context, selected *projectionEntry) {
				if observed {
					return
				}
				observed = true
				require.Same(t, owner, selected)
				require.NoError(t, build.Err())
				if tc.write {
					require.NoError(t, os.WriteFile(path, []byte(replacement), 0o644))
				}
				other := f.readSource(t, peer, 3)
				require.False(t, other.IsError, resultText(other))
				otherSource := extractTextResult(t, other)["source"]
				current := liveEntry(pendingFileProjections, path)
				latest, err := statDiskStamp(path)
				require.NoError(t, err)
				if tc.write {
					require.Contains(t, otherSource, `return "replacement"`)
					require.NotNil(t, current)
					require.NotSame(t, owner, current)
					require.Equal(t, blake3.Sum256([]byte(replacement)), current.rawHash)
					require.False(t, owner.checkedRetired.Load())
					require.False(t, stamp.matches(latest))
				} else {
					require.Contains(t, otherSource, `return "owned"`)
					require.Nil(t, current)
					require.True(t, owner.checkedRetired.Load(), "the peer must perform the checked retirement")
					require.False(t, owner.suspect.Load())
					require.True(t, stamp.matches(latest))
				}
			}))
			actual := f.readSource(t, reader, 4)
			require.True(t, observed, "the registered source read must reach verified owner reuse")
			if !tc.write {
				require.False(t, actual.IsError, resultText(actual))
				require.Contains(t, extractTextResult(t, actual)["source"], `return "owned"`)
				return
			}
			// A physical change may refuse, but it never certifies the old bytes.
			if actual.IsError {
				text := resultText(actual)
				require.True(t, strings.Contains(text, errProjectedSourceMoved.Error()) || strings.Contains(text, "pending"), text)
				return
			}
			if source, ok := extractTextResult(t, actual)["source"].(string); ok {
				require.NotContains(t, source, `return "owned"`)
				require.Contains(t, source, `return "replacement"`)
			} else {
				require.Contains(t, resultText(actual), "pending")
			}
		})
	}
}
