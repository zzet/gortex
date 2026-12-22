package indexer

import "github.com/zzet/gortex/internal/parser/languages"

// silence unused-import warning if golang.go doesn't ship with the
// reference grammar in some build configurations.
var _ = languages.NewGoExtractor
