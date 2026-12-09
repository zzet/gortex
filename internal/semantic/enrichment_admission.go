package semantic

import "context"

// enrichmentAdmissionNodesKey carries a conservative work-size hint from the
// manager to compiler-backed providers. It is deliberately context-scoped: a
// shared provider serves many repositories concurrently, so mutable provider
// state cannot safely describe the repository currently entering admission.
type enrichmentAdmissionNodesKey struct{}

// WithEnrichmentAdmissionNodes attaches the number of enrichable nodes for the
// repository being dispatched. Providers may use it only for scheduling; it
// must not change enrichment results. Negative counts mean no census evidence
// and leave the context unchanged.
func WithEnrichmentAdmissionNodes(ctx context.Context, nodes int) context.Context {
	if nodes < 0 {
		return ctx
	}
	return context.WithValue(ctx, enrichmentAdmissionNodesKey{}, nodes)
}

// EnrichmentAdmissionNodes returns the manager-supplied repository work-size
// hint. ok is false for direct provider calls that bypass Manager; heavyweight
// providers should treat that unknown case conservatively.
func EnrichmentAdmissionNodes(ctx context.Context) (nodes int, ok bool) {
	if ctx == nil {
		return 0, false
	}
	nodes, ok = ctx.Value(enrichmentAdmissionNodesKey{}).(int)
	return nodes, ok
}

type startupCompileKey struct{}

// WithStartupCompile marks ctx as the daemon startup's own enrichment. A
// compiler-backed provider may bound that work (one compile at a time, a
// small go command) so startup's CPU and memory peak stays low; loads for
// edits and the watcher never carry the mark and keep their priority.
func WithStartupCompile(ctx context.Context) context.Context {
	return context.WithValue(ctx, startupCompileKey{}, true)
}

// StartupCompile reports whether ctx carries WithStartupCompile.
func StartupCompile(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	marked, _ := ctx.Value(startupCompileKey{}).(bool)
	return marked
}
