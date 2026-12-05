package mcp

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/indexer"
)

func TestDeadlineDiagnosticsSetupOnlyForBoundedMutations(t *testing.T) {
	for _, tool := range []string{"read_file", "edit_file", "rename_symbol"} {
		for _, timeout := range []time.Duration{-1, time.Second} {
			t.Run(tool+timeout.String(), func(t *testing.T) {
				s := newMutationServer()
				s.facades = newFacadeRegistry()
				s.ToolCallTimeout = timeout
				req := mcplib.CallToolRequest{}
				req.Params.Name = tool
				before := deadlineRequestSequence.Load()
				observed := make(chan *indexer.PublicationStamps, 1)
				handler := func(ctx context.Context, _ mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
					observed <- indexer.PublicationStampsFrom(ctx)
					return mcplib.NewToolResultText("ok"), nil
				}
				result, err := s.runBoundToolHandler(t.Context(), req, handler)
				require.NoError(t, err)
				require.False(t, result.IsError)
				require.Equal(t, tool != "read_file" && timeout > 0, <-observed != nil)
				require.Equal(t, before, deadlineRequestSequence.Load(), "successful calls must not consume timeout IDs")
			})
		}
	}
}

func TestDeadlineDiagnosticsReuseMutationCollector(t *testing.T) {
	s := newMutationServer()
	s.ToolCallTimeout = time.Second
	ctx := indexer.WithPublicationStamps(t.Context())
	collector := indexer.PublicationStampsFrom(ctx)
	req := mcplib.CallToolRequest{}
	req.Params.Name = "edit_file"
	observed := make(chan *indexer.PublicationStamps, 1)
	result, err := s.runBoundToolHandler(ctx, req, func(ctx context.Context, _ mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		observed <- indexer.PublicationStampsFrom(ctx)
		return mcplib.NewToolResultText("ok"), nil
	})
	require.NoError(t, err)
	require.False(t, result.IsError)
	require.Same(t, collector, <-observed)
}

func TestReadTimeoutDoesNotCreateMutationDiagnosticsOrID(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newMutationServer()
		s.ToolCallTimeout = time.Second
		release, finished := make(chan struct{}), make(chan struct{})
		defer func() { close(release); <-finished }()
		before := deadlineRequestSequence.Load()
		req := mcplib.CallToolRequest{}
		req.Params.Name = "read_file"
		observed := make(chan *indexer.PublicationStamps, 1)
		r, err := s.runBoundToolHandler(t.Context(), req, func(ctx context.Context, _ mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
			defer close(finished)
			observed <- indexer.PublicationStampsFrom(ctx)
			<-release
			return mcplib.NewToolResultText("late"), nil
		})
		require.NoError(t, err)
		require.True(t, r.IsError)
		require.Nil(t, <-observed)
		require.NotContains(t, resultText(r), "request_diagnostic=")
		require.Equal(t, before, deadlineRequestSequence.Load())
	})
}
