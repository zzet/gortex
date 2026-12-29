//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/query"
)

type toolHandler func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error)

func (f *reindexGapFixture) call(t *testing.T, handler toolHandler, args map[string]any) string {
	t.Helper()
	req := mcp.CallToolRequest{}
	req.Params.Arguments = args
	type reply struct {
		res *mcp.CallToolResult
		err error
	}
	replies := make(chan reply, 1)
	go func() {
		res, err := handler(t.Context(), req)
		replies <- reply{res, err}
	}()
	select {
	case r := <-replies:
		require.NoError(t, r.err)
		text, ok := singleTextContent(r.res)
		require.True(t, ok)
		return text
	case <-time.After(reindexGapBound):
		f.open()
		f.stuckOnce.Do(func() { close(f.stuck) })
		r := <-replies
		t.Fatalf("%v blocked behind the held re-index: %+v", args, r.res)
		return ""
	}
}

func TestReferenceToolsSeeAReboundCallerOrAParkedOne(t *testing.T) {
	for _, tc := range []struct {
		tool   string
		fireAt int
	}{
		{"safe_delete_symbol", 1}, {"safe_delete_symbol", 2}, {"safe_delete_symbol", 3},
		{"safe_delete_symbol", 4}, {"safe_delete_symbol", 5}, {"safe_delete_symbol", 6},
		{"rename_symbol", 1}, {"move_symbol", 1}, {"inline_symbol", 1},
	} {
		t.Run(fmt.Sprintf("%s, rebound after read %d", tc.tool, tc.fireAt), func(t *testing.T) {
			f := newCrossRepoReindexGapFixture(t)
			owner := f.s.multiIndexer.GetIndexer("repo-a")
			release := make(chan struct{})
			entered := f.holdWriter(t, "resolverCatchup", "a.go", release)
			t.Cleanup(func() { releaseOnce(release) })
			writeGapFile(t, f.a, "package a\n\nfunc Target() any { return 1 }\n")
			done := make(chan error, 1)
			go func() {
				_, err := owner.IncrementalReindexPaths(filepath.Dir(f.a), []string{f.a})
				done <- err
			}()
			awaitGap(t, entered, "the deferred catch-up of a.go")

			moved := filepath.Join(filepath.Dir(f.a), "sub", "moved.go")
			reads := 0
			var once sync.Once
			var catchUpErr error
			spy := edgeReadSpy{Store: f.s.graph, afterIn: func(id string) {
				if id != f.target {
					return
				}
				if reads++; reads < tc.fireAt {
					return
				}
				once.Do(func() {
					releaseOnce(release)
					select {
					case catchUpErr = <-done:
					case <-time.After(reindexGapBound):
						t.Error("the catch-up did not finish")
					}
				})
			}}
			f.s.engine = query.NewEngine(spy)
			if tc.tool == "safe_delete_symbol" {
				f.s.graph = spy
			}
			handler := map[string]toolHandler{
				"safe_delete_symbol": f.s.handleSafeDeleteSymbol, "rename_symbol": f.s.handleRenameSymbol,
				"move_symbol": f.s.handleMoveSymbol, "inline_symbol": f.s.handleInlineSymbol,
			}[tc.tool]

			text := f.call(t, handler, map[string]any{"id": f.target, "new_name": "Renamed", "target_file": moved, "target_package": "sub", "dry_run": false})
			require.NoError(t, catchUpErr)
			if tc.tool == "safe_delete_symbol" {
				assert.NotContains(t, text, `"status":"deleted"`)
			} else {
				assert.Contains(t, text, `"reason":"references_pending_rebind"`)
			}
			assert.True(t, f.targetOnDisk(t), "no file changed")
			assert.NoFileExists(t, moved)
			once.Do(func() {
				releaseOnce(release)
				select {
				case catchUpErr = <-done:
				case <-time.After(reindexGapBound):
					t.Error("the catch-up did not finish")
				}
			})
			require.NoError(t, catchUpErr)
		})
	}
}

func TestInlineRefusesNoCallsitesReadDuringACallerReindex(t *testing.T) {
	f := newCrossRepoReindexGapFixture(t)
	var once sync.Once
	var done <-chan struct{}
	f.s.engine = query.NewEngine(edgeReadSpy{Store: f.s.graph, beforeIn: func(id string) {
		if id == f.target {
			once.Do(func() { done = f.saveCaller(t) })
		}
	}})
	text := f.call(t, f.s.handleInlineSymbol, map[string]any{"id": f.target})
	assert.Contains(t, text, `"reason":"reindex_in_flight"`)
	f.open()
	require.NotNil(t, done)
	awaitGap(t, done, "the re-index of b.go")
}
