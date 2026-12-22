package indexer

import "github.com/zzet/gortex/internal/graph"

// Legacy file repair is a write on the composed delta, never a base-store fallback.
var _ graph.FileIdentityBatchEvicter = (*graph.DeltaWriter)(nil)
