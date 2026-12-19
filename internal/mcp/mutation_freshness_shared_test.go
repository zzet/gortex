package mcp

import (
	"strings"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/zzet/gortex/internal/indexer"
)

func pendingFreshnessReceipt(s *Server, id, repo, path string, generation uint64) *mutationReceipt {
	receipt := &mutationReceipt{
		id:         id,
		repo:       repo,
		path:       path,
		generation: generation,
		done:       make(chan struct{}),
	}
	s.mutationReceipts.Store(id, receipt)
	return receipt
}

func completeFreshnessReceipt(receipt *mutationReceipt, result indexer.MutationResult) {
	receipt.mu.Lock()
	receipt.result = result
	receipt.completed = true
	receipt.mu.Unlock()
	close(receipt.done)
}

func freshnessToolResultText(result *mcpgo.CallToolResult) string {
	if result == nil {
		return ""
	}
	var text strings.Builder
	for _, content := range result.Content {
		if item, ok := content.(mcpgo.TextContent); ok {
			text.WriteString(item.Text)
		}
	}
	return text.String()
}
