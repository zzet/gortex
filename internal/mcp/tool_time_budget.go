package mcp

import (
	"context"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/daemon"
)

// ToolBudget classifies a tool call's time budget with the same facade
// operation selection DispatchClass uses, so the daemon socket and the tool
// firewall bound a facade call exactly like its legacy tool. It runs no
// handler and touches no session state.
func (s *Server) ToolBudget(name string, arguments map[string]any) daemon.MCPToolBudget {
	if !isFacadeToolName(name) || s == nil || s.facades == nil {
		return daemon.ToolBudget(name, arguments)
	}
	if name == "analyze" {
		kind := requestedAnalyzeKind(arguments)
		if spec, known := s.facades.operation(name, kind); known && spec.Legacy != name {
			// The registered analyze aliases have fixed per-tool budgets.
			return daemon.ToolBudget(spec.Legacy, nil)
		}
		if daemon.IsLongBudgetAnalyzeKind(kind) {
			return daemon.MCPToolBudgetLong
		}
		return daemon.MCPToolBudgetDefault
	}
	req := mcpgo.CallToolRequest{}
	req.Params.Arguments = arguments
	operation := facadeRequestOperation(name, req)
	spec, known := s.facades.operation(name, operation)
	if !known {
		return daemon.MCPToolBudgetDefault
	}
	return daemon.ToolBudget(spec.Legacy, normalizeFacadeArguments(spec, arguments))
}

// toolCallBudgetKey carries one tool call's budget class from
// runBoundToolHandler to the generic deadline firewall below it.
type toolCallBudgetKey struct{}

func withToolCallBudget(ctx context.Context, budget daemon.MCPToolBudget) context.Context {
	return context.WithValue(ctx, toolCallBudgetKey{}, budget)
}

func toolCallBudgetFrom(ctx context.Context) (daemon.MCPToolBudget, bool) {
	budget, ok := ctx.Value(toolCallBudgetKey{}).(daemon.MCPToolBudget)
	return budget, ok
}

// toolCallBudgetTimeout is the firewall bound for this call: the default
// bound for resources, prompts and default-class tools, the long bound for
// long-class tools. Non-positive means unbounded.
func toolCallBudgetTimeout(ctx context.Context, fallback time.Duration) time.Duration {
	budget, ok := toolCallBudgetFrom(ctx)
	if !ok {
		return fallback
	}
	return daemon.MCPToolCallBudget(budget, fallback)
}
