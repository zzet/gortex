//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
)

// Reads in a linked worktree after a save whose parse outlived the build
// deadline: they find its text once the parse is done, but never the text of a
// save that is no longer the newest.

const lateSaveID = "repo/edit.go::LateSave"

// lateSaveExtractor holds the first parse of source with the marker, which is
// the save's own, until parsed is closed. The embedded extractor holds the
// next one, which is the rebuild of the worktree.
type lateSaveExtractor struct {
	*lifecycleBlockingExtractor
	held   atomic.Bool
	parsed chan struct{}
}

func (e *lateSaveExtractor) Extract(path string, src []byte) (*parser.ExtractionResult, error) {
	if bytes.Contains(src, e.marker) && e.held.CompareAndSwap(false, true) {
		<-e.parsed
		return e.Extractor.Extract(path, src)
	}
	return e.lifecycleBlockingExtractor.Extract(path, src)
}

type lateSettlement struct {
	sequence uint64
	reason   string
}

type lateSave struct {
	*realCheckoutMutationFixture
	extractor *lateSaveExtractor
	ctx       context.Context
	path      string
	result    *mcplib.CallToolResult
	sequence  uint64
	settled   chan lateSettlement
}

// startLateSave renames New to LateSave in the worktree. The save has returned
// without a file view, its parse is still held.
func startLateSave(t *testing.T, session string) *lateSave {
	t.Helper()
	linkedPendingEnv(t)
	e := &lateSaveExtractor{
		lifecycleBlockingExtractor: &lifecycleBlockingExtractor{
			marker: []byte("LateSave"), entered: make(chan struct{}), release: make(chan struct{}),
		},
		parsed: make(chan struct{}),
	}
	s := &lateSave{extractor: e, settled: make(chan lateSettlement, 8)}
	s.realCheckoutMutationFixture = newRealCheckoutMutationFixtureWithRegistry(t, func(registry *parser.Registry) {
		goExtractor, found := registry.GetByLanguage("go")
		require.True(t, found)
		e.Extractor = goExtractor
		registry.Register(e)
	})
	s.path = filepath.Join(s.worktree, "edit.go")
	e.diskPath.Store(&s.path)
	// Both must be free before the fixture waits for its workers.
	t.Cleanup(e.unblock)
	t.Cleanup(func() {
		select {
		case <-e.parsed:
		default:
			close(e.parsed)
		}
	})
	s.srv.mutationReindexWait = 20 * time.Millisecond
	s.srv.lateFileProjectionHook = func(record *mutationCommitRecord, reason string) {
		s.settled <- lateSettlement{record.snapshot().CommitSeq, reason}
	}
	ctx, cancel := context.WithTimeout(WithSessionCWD(guardE2ESession(t, s.srv, session), s.worktree), time.Minute)
	t.Cleanup(cancel)
	s.ctx = ctx

	s.result = guardE2ECall(t, s.srv, ctx, 2, "edit_file", map[string]any{
		"path": "repo/edit.go", "old_string": "func New() {}", "new_string": "func LateSave() {}", "format": "json",
	})
	ack := lifecycleResultPayload(t, s.result)
	require.Equal(t, "committed", ack["disk_status"])
	require.Equal(t, "build_deadline", ack["file_reason"])
	require.Nil(t, liveEntry(pendingFileProjections, s.path))
	s.sequence = uint64(ack["commit_seq"].(float64))
	return s
}

// awaitRebuild returns once the rebuild of the worktree is held in the parser.
func (s *lateSave) awaitRebuild(t *testing.T) {
	t.Helper()
	select {
	case <-s.extractor.entered:
	case <-s.ctx.Done():
		t.Fatal("the rebuild of the worktree did not reach the parser")
	}
}

// finishParse lets the parse of the save end and returns why its text was not
// published, or an empty reason.
func (s *lateSave) finishParse(t *testing.T) string {
	t.Helper()
	close(s.extractor.parsed)
	for {
		select {
		case settled := <-s.settled:
			if settled.sequence == s.sequence {
				return settled.reason
			}
		case <-s.ctx.Done():
			t.Fatal("the late parse was neither published nor refused")
		}
	}
}

func TestLinkedReadsFindASaveParsedAfterItsDeadline(t *testing.T) {
	s := startLateSave(t, "late-file-view")
	s.awaitRebuild(t)
	readSource := func(id int) *mcplib.CallToolResult {
		t.Helper()
		return guardE2ECall(t, s.srv, s.ctx, id, "get_symbol_source", map[string]any{"id": lateSaveID, "context_lines": 0, "format": "json"})
	}
	require.True(t, readSource(3).IsError, "the new name is found before the parse is done: this test proves nothing")

	require.Empty(t, s.finishParse(t))
	found := readSource(4)
	require.False(t, found.IsError, viewResultText(t, found))
	source, _ := extractTextResult(t, found)["source"].(string)
	require.Equal(t, "func LateSave() {}", strings.TrimSpace(source))
	// Debug output keeps the search on the index path, which binds entries.
	search := guardE2ECall(t, s.srv, s.ctx, 5, "search_symbols", map[string]any{"query": "LateSave", "debug": true, "format": "json"})
	require.False(t, search.IsError, viewResultText(t, search))
	require.Contains(t, viewResultText(t, search), lateSaveID)
	requireWithdrawnTreeAnswer(t, s.realCheckoutMutationFixture, "search_symbols", search)

	route, known, err := s.store.Catalog().GetCheckoutRoute(s.ctx, s.checkoutID)
	require.NoError(t, err)
	require.True(t, known)
	require.Equal(t, store_sqlite.RoutePending, route.State, "the worktree was rebuilt meanwhile: this test proves nothing")
}

func TestLateParseNeverPublishesOutdatedText(t *testing.T) {
	for _, tc := range []struct {
		name string
		// rebuilding leaves the rebuild of the worktree held in the parser.
		rebuilding bool
		change     func(t *testing.T, s *lateSave)
		reasons    []string
	}{
		{"newer save", false, func(t *testing.T, s *lateSave) {
			newer := guardE2ECall(t, s.srv, s.ctx, 3, "edit_file", map[string]any{
				"path": "repo/edit.go", "old_string": "LateSave", "new_string": "NewerSave", "format": "json",
			})
			require.Equal(t, "committed", lifecycleResultPayload(t, newer)["disk_status"])
		}, []string{"readback_changed", "graph_published"}},
		{"written outside", true, func(t *testing.T, s *lateSave) {
			require.NoError(t, os.WriteFile(s.path, []byte("package repo\n\nfunc OutsideWrite() {}\n"), 0o644))
		}, []string{"readback_changed"}},
		{"worktree rebuilt", false, func(t *testing.T, s *lateSave) {
			s.awaitMutation(t, s.worktree, s.result)
		}, []string{"graph_published"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := startLateSave(t, "late-file-view-order")
			if tc.rebuilding {
				s.awaitRebuild(t)
			} else {
				s.extractor.unblock()
			}
			tc.change(t, s)
			require.Contains(t, tc.reasons, s.finishParse(t))
			if entry := liveEntry(pendingFileProjections, s.path); entry != nil {
				require.Nil(t, entry.layer.NodeByID(lateSaveID))
			}
		})
	}
}

// Between the last look at the file and the publication, a write can still
// announce itself or publish its own text. Either one wins.
func TestLateProjectionReplacesOnlyTheOwnerItSaw(t *testing.T) {
	t.Setenv("GORTEX_PROJECTION", "1")
	f := newProjectionFixture(t)
	registry := newPendingProjections()
	path := filepath.Join(f.dir, "a.go")
	older := f.edit("a.go", "package p\n\nfunc Older() {}\n")
	late := f.edit("a.go", "package p\n\nfunc Late() {}\n")
	newer := f.edit("a.go", "package p\n\nfunc Newer() {}\n")

	require.NoError(t, registry.publish(older))
	observed := registry.captureReadExpectation(older.key)
	registry.markSuspect(path)
	require.ErrorIs(t, registry.publishLate(late, observed), projectionSuperseded)
	require.Same(t, older, liveEntry(registry, path))

	// This look at the file came after the event, so the event says nothing
	// against the bytes it found.
	require.NoError(t, registry.publishLate(late, registry.captureReadExpectation(late.key)))
	require.Same(t, late, liveEntry(registry, path))
	require.False(t, late.suspect.Load())

	observed = registry.captureReadExpectation(late.key)
	require.NoError(t, registry.publish(newer))
	require.ErrorIs(t, registry.publishLate(late, observed), projectionSuperseded)
	require.ErrorIs(t, registry.publishLate(late, registry.captureReadExpectation(late.key)), projectionSuperseded)
	require.Same(t, newer, liveEntry(registry, path))
}
