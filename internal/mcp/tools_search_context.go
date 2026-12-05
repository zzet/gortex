package mcp

import (
	"context"
	"errors"
	"strings"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/query"
)

// searchSymbolsScopedContextErr is the request-scoped equivalent of
// Engine.SearchSymbolsScoped. It preserves ranked-candidate order while
// passing the caller context into the engine's contextual search path.
func searchSymbolsScopedContextErr(ctx context.Context, eng *query.Engine, queryText string, limit int, scope query.QueryOptions) ([]*graph.Node, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ranked, err := eng.SearchSymbolsRankedContextErr(ctx, queryText, limit, scope, scope.RerankContext)
	if err != nil {
		return nil, err
	}
	nodes := make([]*graph.Node, 0, len(ranked))
	for _, candidate := range ranked {
		if candidate != nil && candidate.Node != nil {
			nodes = append(nodes, candidate.Node)
		}
	}
	return nodes, nil
}

// fetchAndMergeBM25TimedContext is the request-scoped search-assist fetch.
// The legacy helper remains unchanged for callers that do not carry a request
// context. Canceled calls publish no partial candidate set.
func fetchAndMergeBM25TimedContext(ctx context.Context, eng *query.Engine, original string, expanded []string, fetchLimit int, scope query.QueryOptions, timings *query.SearchTimings) (merged []*graph.Node, primaryCount int) {
	results, count, _ := fetchAndMergeBM25TimedContextErr(ctx, eng, original, expanded, fetchLimit, scope, timings)
	return results, count
}

func fetchAndMergeBM25TimedContextErr(ctx context.Context, eng *query.Engine, original string, expanded []string, fetchLimit int, scope query.QueryOptions, timings *query.SearchTimings) (merged []*graph.Node, primaryCount int, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return nil, 0, ctx.Err()
	}

	scope.SkipInnerRerank = true
	primaryStart := time.Now()
	primary, err := searchSymbolsScopedContextErr(ctx, eng, original, fetchLimit, scope)
	if err != nil {
		return nil, 0, err
	}
	primaryCount = len(primary)
	if timings != nil {
		timings.BM25PrimaryMS += time.Since(primaryStart).Milliseconds()
	}

	cleanedExpansion := make([]string, 0, len(expanded))
	for _, term := range expanded {
		if ctx.Err() != nil {
			return nil, 0, ctx.Err()
		}
		term = strings.TrimSpace(term)
		if term != "" {
			cleanedExpansion = append(cleanedExpansion, term)
		}
	}
	if len(cleanedExpansion) == 0 {
		return primary, primaryCount, nil
	}

	seen := make(map[string]bool, len(primary)+fetchLimit)
	merged = make([]*graph.Node, 0, len(primary)+fetchLimit)
	for _, node := range primary {
		if node == nil || seen[node.ID] {
			continue
		}
		seen[node.ID] = true
		merged = append(merged, node)
	}

	combined := strings.Join(cleanedExpansion, " ")
	expansionScope := scope
	expansionScope.SkipExactNameSplice = true
	expansionStart := time.Now()
	extra, err := searchSymbolsScopedContextErr(ctx, eng, combined, fetchLimit, expansionScope)
	if err != nil {
		return nil, 0, err
	}
	if timings != nil {
		timings.BM25ExpansionMS += time.Since(expansionStart).Milliseconds()
	}
	for _, node := range extra {
		if node == nil || seen[node.ID] {
			continue
		}
		seen[node.ID] = true
		merged = append(merged, node)
	}

	// Keep the exact-name rescue batched. An admitted read failure must
	// discard the candidates already returned by primary and expanded BM25.
	if ctx.Err() != nil {
		return nil, 0, ctx.Err()
	}
	if rdr, ok := graphReaderFromEngine(eng); ok {
		var nameMap map[string][]*graph.Node
		if checked, ok := rdr.(interface {
			FindNodesByNamesContext(context.Context, []string) (map[string][]*graph.Node, error)
		}); ok {
			var err error
			nameMap, err = checked.FindNodesByNamesContext(graph.WithSymbolSearchRead(ctx), cleanedExpansion)
			if err != nil {
				return nil, 0, err
			}
		} else {
			nameMap = rdr.FindNodesByNames(cleanedExpansion)
		}
		if ctx.Err() != nil {
			return nil, 0, ctx.Err()
		}
		for _, term := range cleanedExpansion {
			for _, node := range nameMap[term] {
				if ctx.Err() != nil {
					return nil, 0, ctx.Err()
				}
				if node == nil || seen[node.ID] {
					continue
				}
				if node.Kind == graph.KindFile || node.Kind == graph.KindImport {
					continue
				}
				if !scope.ScopeAllows(node) {
					continue
				}
				seen[node.ID] = true
				merged = append(merged, node)
			}
		}
	}
	return merged, primaryCount, nil
}

func symbolSearchRetrievalFailure(ctx context.Context, err error) (*mcpgo.CallToolResult, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil, err
	}
	if store_sqlite.IsSymbolSearchBusy(err) {
		return NewStructuredErrorResult(StructuredError{
			ErrorCode: ErrCodeStoreBusy,
			Message:   "The symbol search store is busy. Retry the search shortly.",
			Retriable: true,
		}), nil
	}
	return nil, err
}
