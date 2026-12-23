//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// busySummaryReader holds a summary's first checked store scope until the
// scope's own deadline, as a saturated reader pool does. Later scopes reach
// the selected view.
type busySummaryReader struct {
	graph.Reader
	scopes  int
	inFirst func(context.Context)
}

func (r *busySummaryReader) WithFileEditingContextReader(ctx context.Context, fn func(context.Context, graph.FileEditingContextRows) error) error {
	r.scopes++
	if r.scopes > 1 {
		return graph.WithFileEditingContextReader(ctx, r.Reader, fn)
	}
	<-ctx.Done()
	if r.inFirst != nil {
		r.inFirst(ctx)
	}
	return ctx.Err()
}

// A linked checkout's selected view holds the bytes on disk, so the read
// publishes no projection. When the store then runs out of its 30ms scope,
// the file's own definitions must still answer, labelled pending, as they do
// on the primary checkout. Bytes that changed meanwhile must not.
func TestLinkedCheckoutSummaryServesDefinitionsWhenStoreIsBusy(t *testing.T) {
	selectedProjectionRegistry(t)
	t.Setenv("GORTEX_QUERY_LOG_DISABLE", "1")
	f := newCleanLinkedSourceFixture(t)
	const id = "repo/main.go::Target"
	for i, tc := range []struct {
		name          string
		window        time.Duration
		outliveWindow bool
		changeBytes   bool
		scopes        int
	}{
		{name: "parsed definitions", window: 10 * time.Second, scopes: 1},
		{name: "projection window spent", window: time.Second, outliveWindow: true, scopes: 2},
		{name: "bytes changed under the same stamp", window: 10 * time.Second, changeBytes: true, scopes: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := f.roots[1]
			path := filepath.Join(root, "main.go")
			raw, err := os.ReadFile(path)
			require.NoError(t, err)
			stamp, err := statDiskStamp(path)
			require.NoError(t, err)

			busy := &busySummaryReader{inFirst: func(ctx context.Context) {
				if tc.outliveWindow {
					if window, ok := ctx.Value(projectedSourceDeadlineKey{}).(time.Time); ok {
						time.Sleep(time.Until(window) + time.Millisecond)
					}
				}
				if tc.changeBytes {
					changed := bytes.Replace(raw, []byte("Target"), []byte("Tarmac"), 1)
					require.NoError(t, os.WriteFile(path, changed, 0o600))
					require.NoError(t, os.Chtimes(path, stamp.info.ModTime(), stamp.info.ModTime()))
					after, statErr := statDiskStamp(path)
					require.NoError(t, statErr)
					require.True(t, stamp.matches(after), "content changed without a disk stamp change")
				}
			}}
			leaf, ok := f.srv.facades.legacy("get_file_summary")
			require.True(t, ok)
			f.srv.facades.capture(leaf.tool, func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
				view := requestViewFromContext(ctx)
				require.True(t, view.routed(), "the linked checkout reads its own view")
				// An empty editor overlay changes no rows. It reaches the
				// summary's store read only, so the selected-view proof runs
				// against the real reader.
				busy.Reader = view.reader
				return leaf.handler(WithOverlayView(ctx, graph.NewOverlaidViewWithLayer(busy, nil)), req)
			})
			defer f.srv.facades.capture(leaf.tool, leaf.handler)

			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			session := f.session(t, context.WithValue(ctx, projectedReadBudgetKey{}, tc.window), root, "linked-busy-"+tc.name)
			result, err := externalVersionRegisteredCall(f.srv, session, 100+i, "read", map[string]any{
				"operation": "summary", "target": map[string]any{"file": "main.go"},
				"output": map[string]any{"format": "json", "max_bytes": 0},
			})
			require.NoError(t, err)
			reply := extractTextResult(t, result)
			freshness := resultFreshness(t, result)
			require.Equal(t, "pending", freshness["graph_freshness"], "%v", reply)
			require.Equal(t, "store_busy", freshness["reason"])
			require.Equal(t, false, freshness["complete"])
			require.Empty(t, reply["edges"])
			require.Nil(t, liveEntry(pendingFileProjections, path), "the read publishes no owner")

			nodes, _ := reply["nodes"].([]any)
			ids := make([]any, 0, len(nodes))
			for _, node := range nodes {
				ids = append(ids, node.(map[string]any)["id"])
			}
			if tc.changeBytes {
				require.Empty(t, ids, "rows of the replaced bytes must not answer")
			} else {
				require.Contains(t, ids, id)
			}
			require.Equal(t, tc.scopes, busy.scopes)
		})
	}
}
