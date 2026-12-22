package indexer

import "github.com/zzet/gortex/internal/graph/store_sqlite"

// basedRefusal is a refusal held by nothing but generations built on the
// generation.
var basedRefusal = &store_sqlite.GenerationReferencedError{Refs: store_sqlite.ViewGenerationReferences{Based: true}}
