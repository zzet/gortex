package query

import (
	"context"

	"github.com/zzet/gortex/internal/search"
)

func liveRequestContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func requestTextSearchErr(ctx context.Context, backend search.Backend, query string, limit int) ([]search.SearchResult, error) {
	ctx = liveRequestContext(ctx)
	if backend == nil || ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if contextual, ok := backend.(search.ContextSearchErrorBackend); ok {
		return contextual.SearchContextErr(ctx, query, limit)
	}
	var results []search.SearchResult
	if contextual, ok := backend.(search.ContextBackend); ok {
		results = contextual.SearchContext(ctx, query, limit)
	} else {
		results = backend.Search(query, limit)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return results, nil
}

// requestRawTextSearchErr unwraps a hybrid to its text backend and reports
// whether a symbol searcher answered directly. An opaque or nested hybrid
// backend may still return fused scores.
func requestRawTextSearchErr(ctx context.Context, backend search.Backend, query string, limit int) ([]search.SearchResult, bool, error) {
	if swap, ok := backend.(*search.Swappable); ok {
		inner, release := swap.AcquireBackend()
		defer release()
		backend = inner
	}
	if hybrid, ok := backend.(*search.HybridBackend); ok {
		backend = hybrid.TextBackend()
	}
	_, storeText := backend.(*search.SymbolSearcherBackend)
	results, err := requestTextSearchErr(ctx, backend, query, limit)
	return results, storeText, err
}

type requestBundleAnswer struct {
	bundles       []search.SymbolBundle
	supported     bool
	authoritative bool
	failed        bool
	err           error
}

func failedBundleAnswer(err error) requestBundleAnswer {
	return requestBundleAnswer{supported: true, authoritative: true, failed: true, err: err}
}

func requestSymbolBundles(ctx context.Context, backend search.Backend, query string, limit int) requestBundleAnswer {
	ctx = liveRequestContext(ctx)
	if backend == nil || ctx.Err() != nil {
		return failedBundleAnswer(ctx.Err())
	}
	if source, ok := backend.(search.ContextBundleSearchErrorBackend); ok {
		bundles, err := source.SearchSymbolBundlesContextErr(ctx, query, limit)
		if ctx.Err() != nil {
			return failedBundleAnswer(ctx.Err())
		}
		if err != nil {
			return failedBundleAnswer(err)
		}
		return requestBundleAnswer{bundles: bundles, supported: true, authoritative: bundles != nil}
	}
	if contextual, ok := backend.(search.ContextSymbolBundleSearcherBackend); ok {
		bundles := contextual.SearchSymbolBundlesContext(ctx, query, limit)
		if ctx.Err() != nil {
			return failedBundleAnswer(ctx.Err())
		}
		return requestBundleAnswer{bundles: bundles, supported: true, authoritative: bundles != nil}
	}
	legacy, ok := backend.(search.SymbolBundleSearcherBackend)
	if !ok {
		return requestBundleAnswer{}
	}
	bundles := legacy.SearchSymbolBundles(query, limit)
	if ctx.Err() != nil {
		return failedBundleAnswer(ctx.Err())
	}
	return requestBundleAnswer{bundles: bundles, supported: true, authoritative: bundles != nil}
}

func requestScopedSymbolBundles(ctx context.Context, backend search.Backend, query string, repoAllow []string, limit int) requestBundleAnswer {
	ctx = liveRequestContext(ctx)
	if backend == nil || ctx.Err() != nil {
		return failedBundleAnswer(ctx.Err())
	}
	if source, ok := backend.(search.ContextBundleSearchErrorBackend); ok {
		bundles, err := source.SearchSymbolBundlesScopedContextErr(ctx, query, repoAllow, limit)
		if ctx.Err() != nil {
			return failedBundleAnswer(ctx.Err())
		}
		if err != nil {
			return failedBundleAnswer(err)
		}
		return requestBundleAnswer{bundles: bundles, supported: true, authoritative: bundles != nil}
	}
	if contextual, ok := backend.(search.ScopedContextSymbolBundleSearcherBackend); ok {
		bundles := contextual.SearchSymbolBundlesScopedContext(ctx, query, repoAllow, limit)
		if ctx.Err() != nil {
			return failedBundleAnswer(ctx.Err())
		}
		return requestBundleAnswer{bundles: bundles, supported: true, authoritative: bundles != nil}
	}
	legacy, ok := backend.(search.ScopedSymbolBundleSearcherBackend)
	if !ok {
		return requestBundleAnswer{}
	}
	bundles := legacy.SearchSymbolBundlesScoped(query, repoAllow, limit)
	if ctx.Err() != nil {
		return failedBundleAnswer(ctx.Err())
	}
	return requestBundleAnswer{bundles: bundles, supported: true, authoritative: bundles != nil}
}

func requestVectorChannel(ctx context.Context, backend search.Backend, query string, limit int) ([]string, search.ChannelTimings) {
	ctx = liveRequestContext(ctx)
	if backend == nil || ctx.Err() != nil {
		return nil, search.ChannelTimings{}
	}
	if contextual, ok := backend.(search.ContextVectorChannelOnly); ok {
		ids, timings := contextual.VectorChannelOnlyContext(ctx, query, limit)
		if ctx.Err() != nil {
			return nil, search.ChannelTimings{}
		}
		return ids, timings
	}
	legacy, ok := backend.(interface {
		VectorChannelOnly(string, int) ([]string, search.ChannelTimings)
	})
	if !ok {
		return nil, search.ChannelTimings{}
	}
	ids, timings := legacy.VectorChannelOnly(query, limit)
	if ctx.Err() != nil {
		return nil, search.ChannelTimings{}
	}
	return ids, timings
}

func requestSearchChannels(ctx context.Context, backend search.Backend, query string, limit int) ([]search.SearchResult, []string, search.ChannelTimings) {
	text, vector, timings, _ := requestSearchChannelsErr(ctx, backend, query, limit)
	return text, vector, timings
}

func requestSearchChannelsErr(ctx context.Context, backend search.Backend, query string, limit int) ([]search.SearchResult, []string, search.ChannelTimings, error) {
	ctx = liveRequestContext(ctx)
	if backend == nil || ctx.Err() != nil {
		return nil, nil, search.ChannelTimings{}, ctx.Err()
	}
	if contextual, ok := backend.(search.ContextTimedChannelSearchErrorBackend); ok {
		return contextual.SearchChannelsTimedContextErr(ctx, query, limit)
	}
	if contextual, ok := backend.(search.ContextTimedChannelSearcher); ok {
		text, vector, timings := contextual.SearchChannelsTimedContext(ctx, query, limit)
		if ctx.Err() != nil {
			return nil, nil, search.ChannelTimings{}, ctx.Err()
		}
		return text, vector, timings, nil
	}
	if contextual, ok := backend.(search.ContextChannelSearcher); ok {
		text, vector := contextual.SearchChannelsContext(ctx, query, limit)
		if ctx.Err() != nil {
			return nil, nil, search.ChannelTimings{}, ctx.Err()
		}
		return text, vector, search.ChannelTimings{}, nil
	}
	if contextual, ok := backend.(search.ContextSearchErrorBackend); ok {
		text, err := contextual.SearchContextErr(ctx, query, limit)
		return text, nil, search.ChannelTimings{}, err
	}
	if contextual, ok := backend.(search.ContextBackend); ok {
		text := contextual.SearchContext(ctx, query, limit)
		if ctx.Err() != nil {
			return nil, nil, search.ChannelTimings{}, ctx.Err()
		}
		return text, nil, search.ChannelTimings{}, nil
	}
	if timed, ok := backend.(interface {
		SearchChannelsTimed(string, int) ([]search.SearchResult, []string, search.ChannelTimings)
	}); ok {
		text, vector, timings := timed.SearchChannelsTimed(query, limit)
		if ctx.Err() != nil {
			return nil, nil, search.ChannelTimings{}, ctx.Err()
		}
		return text, vector, timings, nil
	}
	if channels, ok := backend.(search.ChannelSearcher); ok {
		text, vector := channels.SearchChannels(query, limit)
		if ctx.Err() != nil {
			return nil, nil, search.ChannelTimings{}, ctx.Err()
		}
		return text, vector, search.ChannelTimings{}, nil
	}
	text, err := requestTextSearchErr(ctx, backend, query, limit)
	return text, nil, search.ChannelTimings{}, err
}

func requestPathScopedSymbolBundles(ctx context.Context, backend search.Backend, query string, repos, paths []string, limit int) requestBundleAnswer {
	ctx = liveRequestContext(ctx)
	if ctx.Err() != nil {
		return failedBundleAnswer(ctx.Err())
	}
	if source, ok := backend.(search.ContextBundleSearchErrorBackend); ok {
		bundles, handled, err := source.SearchSymbolBundlesPathScopedContextErr(ctx, query, repos, paths, limit)
		if ctx.Err() != nil {
			return failedBundleAnswer(ctx.Err())
		}
		if err != nil {
			return failedBundleAnswer(err)
		}
		return requestBundleAnswer{bundles: bundles, supported: true, authoritative: handled, failed: handled && bundles == nil}
	}
	source, ok := backend.(search.PathScopedContextSymbolBundleSearcherBackend)
	if !ok {
		return requestBundleAnswer{}
	}
	bundles, handled := source.SearchSymbolBundlesPathScopedContext(ctx, query, repos, paths, limit)
	if ctx.Err() != nil {
		return failedBundleAnswer(ctx.Err())
	}
	return requestBundleAnswer{bundles: bundles, supported: true, authoritative: handled, failed: handled && bundles == nil}
}
