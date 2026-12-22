//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/indexer"
)

func TestAdmissionDeadlineIdentifiesRequestCheckoutAndPhase(t *testing.T) {
	for _, phase := range []string{"checkout_cycle_lock", "shared_build_lane", "checkout_route", "graph_refresh"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newMutationServer()
				s.facades = newFacadeRegistry()
				s.ToolCallTimeout = time.Second
				release, finished := make(chan struct{}), make(chan struct{})
				defer func() { close(release); <-finished }()
				handler := func(ctx context.Context, _ mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
					defer close(finished)
					finish := indexer.BeginPublicationWait(ctx, "checkout-deadline-fixture", phase)
					defer finish()
					<-release
					return mcplib.NewToolResultText("late"), nil
				}
				response, err := s.boundToolHandler(handler)(t.Context(), writeFileRequest(nil))
				require.NoError(t, err)
				require.True(t, response.IsError)
				line, _, _ := strings.Cut(resultText(response), "\n")
				var diagnostic struct {
					RequestID string `json:"request_id"`
					indexer.PublicationWaitSnapshot
				}
				require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(line, "request_diagnostic=")), &diagnostic))
				require.NotEmpty(t, diagnostic.RequestID)
				require.Equal(t, "checkout-deadline-fixture", diagnostic.CheckoutID)
				require.Equal(t, phase, diagnostic.BlockingPhase)
				require.True(t, diagnostic.Waiting)
				t.Log(line)
			})
		})
	}
}
