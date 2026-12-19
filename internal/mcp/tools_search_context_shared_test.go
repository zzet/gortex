package mcp

import (
	"context"
	"sync"
	"sync/atomic"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

type searchSymbolsContextBackend struct {
	block             bool
	started           chan struct{}
	startOnce         sync.Once
	bundles           []search.SymbolBundle
	contextCalls      atomic.Int32
	legacyBundleCalls atomic.Int32
	legacySearchCalls atomic.Int32
}

func (*searchSymbolsContextBackend) Add(string, ...string) {}
func (*searchSymbolsContextBackend) Remove(string)         {}
func (b *searchSymbolsContextBackend) Search(string, int) []search.SearchResult {
	b.legacySearchCalls.Add(1)
	return nil
}
func (*searchSymbolsContextBackend) Count() int { return 1 }
func (*searchSymbolsContextBackend) Close()     {}

func (b *searchSymbolsContextBackend) SearchSymbolBundles(_ string, _ int) []search.SymbolBundle {
	b.legacyBundleCalls.Add(1)
	return b.bundles
}

func (b *searchSymbolsContextBackend) SearchSymbolBundlesContext(ctx context.Context, _ string, _ int) []search.SymbolBundle {
	b.contextCalls.Add(1)
	b.startOnce.Do(func() {
		if b.started != nil {
			close(b.started)
		}
	})
	if b.block {
		<-ctx.Done()
		return nil
	}
	return b.bundles
}

func newSearchSymbolsContextServer(backend search.Backend) *Server {
	g := graph.New()
	eng := query.NewEngine(g)
	eng.SetSearch(backend)
	eng.SetRerank(nil)
	return NewServer(eng, g, nil, nil, zap.NewNop(), nil)
}

func searchSymbolsContextRequest(queryText string) mcpgo.CallToolRequest {
	req := mcpgo.CallToolRequest{}
	req.Params.Arguments = map[string]any{
		"query":  queryText,
		"limit":  5,
		"assist": "off",
	}
	return req
}

type searchSymbolsContextResponse struct {
	result *mcpgo.CallToolResult
	err    error
}

func callSearchSymbolsContext(srv *Server, ctx context.Context, req mcpgo.CallToolRequest) <-chan searchSymbolsContextResponse {
	done := make(chan searchSymbolsContextResponse, 1)
	go func() {
		result, err := srv.handleSearchSymbols(ctx, req)
		done <- searchSymbolsContextResponse{result: result, err: err}
	}()
	return done
}
