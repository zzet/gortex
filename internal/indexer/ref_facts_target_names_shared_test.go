package indexer

import "github.com/zzet/gortex/internal/graph"

// The per-save delta serves the name-only read.
var _ refFactNameReader = (*graph.DeltaWriter)(nil)
