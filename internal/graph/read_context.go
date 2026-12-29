package graph

import "context"

type backgroundReadPoolKey struct{}

// WithBackgroundReadPool marks work that can use a separate pool on readers
// supporting that policy. The owner passes the marked context to BindReadContext.
func WithBackgroundReadPool(ctx context.Context) context.Context {
	return context.WithValue(ctx, backgroundReadPoolKey{}, true)
}

// BackgroundReadPoolRequested reports the pool choice carried by ctx.
func BackgroundReadPoolRequested(ctx context.Context) bool {
	background, _ := ctx.Value(backgroundReadPoolKey{}).(bool)
	return background
}

// ReadContextBinder is implemented by readers whose long whole-store reads
// can honour a caller's context: BindReadContext returns a reader over the
// same data whose paged reads stop within one page once ctx ends (and so stop
// pinning the store's WAL snapshot). A request handler binds its reader
// before handing it to an analysis walk, so an abandoned request stops
// reading shortly after its deadline instead of running to completion.
type ReadContextBinder interface {
	BindReadContext(ctx context.Context) Reader
}

// BindReadContext returns r bound to ctx when r supports it, r otherwise.
func BindReadContext(r Reader, ctx context.Context) Reader {
	if r == nil || ctx == nil {
		return r
	}
	if b, ok := r.(ReadContextBinder); ok {
		return b.BindReadContext(ctx)
	}
	return r
}

type cancellableScansKey struct{}

// WithCancellableScans lets whole-store scans of a reader bound to ctx stop early with a partial result.
func WithCancellableScans(ctx context.Context) context.Context {
	return context.WithValue(ctx, cancellableScansKey{}, true)
}

// CancellableScansRequested reports whether the caller accepts partial scans and checks ctx.Err() itself.
func CancellableScansRequested(ctx context.Context) bool {
	return ctx != nil && ctx.Value(cancellableScansKey{}) == true
}

// RepoNodesContext is r.GetRepoNodes, cut short once ctx ends. The caller checks ctx.Err() before it uses the result.
func RepoNodesContext(ctx context.Context, r Reader, repoPrefix string) []*Node {
	if bound, ok := r.(interface {
		GetRepoNodesContext(context.Context, string) []*Node
	}); ok {
		return bound.GetRepoNodesContext(ctx, repoPrefix)
	}
	return r.GetRepoNodes(repoPrefix)
}

type symbolSearchReadKey struct{}

// WithSymbolSearchRead marks supplemental reads that must report search storage errors.
func WithSymbolSearchRead(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if IsSymbolSearchRead(ctx) {
		return ctx
	}
	return context.WithValue(ctx, symbolSearchReadKey{}, true)
}

// IsSymbolSearchRead reports whether the caller is a checked symbol search.
func IsSymbolSearchRead(ctx context.Context) bool {
	return ctx != nil && ctx.Value(symbolSearchReadKey{}) == true
}

// GetNodesByIDsContext uses the selected reader's cancellable batch when
// available and retains compatibility with ordinary in-memory Readers.
func GetNodesByIDsContext(ctx context.Context, reader Reader, ids []string) (map[string]*Node, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if reader == nil || ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if checked, ok := reader.(contextNodesByIDsReader); ok {
		return checked.GetNodesByIDsContext(ctx, ids)
	}
	nodes := reader.GetNodesByIDs(ids)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nodes, nil
}
