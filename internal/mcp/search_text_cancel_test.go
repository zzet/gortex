//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

// A cancelled scan returns only the matches it had reached, so neither tool
// may answer with them as if the whole corpus had been searched.
func TestTextScanToolsReportACancelledRequest(t *testing.T) {
	srv := setupDeclServer(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := srv.handleSearchText(ctx, makeReq("search_text", map[string]any{"query": "helperFn("}))
	require.ErrorIs(t, err, context.Canceled)
	_, err = srv.handleFindDeclaration(ctx, makeReq("find_declaration", map[string]any{"use_site": "helperFn("}))
	require.ErrorIs(t, err, context.Canceled)
	_, err = srv.handleFindDeclaration(ctx, makeReq("find_declaration", map[string]any{"use_site": `helperFn\(`, "regex": true}))
	require.ErrorIs(t, err, context.Canceled)
}

// scanCheckContext records whether the streaming scanner asked for its state.
type scanCheckContext struct {
	context.Context
	scanned atomic.Bool
}

func (c *scanCheckContext) Err() error {
	var pcs [16]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs[:])])
	for {
		frame, more := frames.Next()
		if strings.Contains(frame.Function, "/internal/search/trigram.") {
			c.scanned.Store(true)
		}
		if !more {
			return c.Context.Err()
		}
	}
}

// A scan under any other context would read every file after the request ended.
func TestTextScanToolsScanUnderTheRequestContext(t *testing.T) {
	for name, scan := range map[string]func(*Server, context.Context) error{
		"search_text literal": func(srv *Server, ctx context.Context) error {
			_, err := srv.handleSearchText(ctx, makeReq("search_text", map[string]any{"query": "helperFn("}))
			return err
		},
		"search_text regexp": func(srv *Server, ctx context.Context) error {
			_, err := srv.handleSearchText(ctx, makeReq("search_text", map[string]any{"query": `helperFn\(`, "regexp": true}))
			return err
		},
		"find_declaration literal": func(srv *Server, ctx context.Context) error {
			_, err := srv.handleFindDeclaration(ctx, makeReq("find_declaration", map[string]any{"use_site": "helperFn("}))
			return err
		},
		"find_declaration regexp": func(srv *Server, ctx context.Context) error {
			_, err := srv.handleFindDeclaration(ctx, makeReq("find_declaration", map[string]any{"use_site": `helperFn\(`, "regex": true}))
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			// The first search of a repository streams; a later one may use an index.
			srv := setupDeclServer(t)
			ctx := &scanCheckContext{Context: t.Context()}
			require.NoError(t, scan(srv, ctx))
			require.True(t, ctx.scanned.Load(), "the scan ran under another context")
		})
	}
}
