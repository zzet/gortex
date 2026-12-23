package indexer

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

func goModuleRestubTarget(e *graph.Edge, fallback string) string {
	if spec, ok := e.Meta["go_import"].(string); ok && spec != "" && e.CrossRepo && strings.HasSuffix(e.FilePath, ".go") {
		return graph.UnresolvedMarker + "extern::" + spec
	}
	return fallback
}
