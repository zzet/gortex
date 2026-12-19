package indexer

import (
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

// newAssetTestIndexer registers the code + asset extractors the
// content-admission gate keys off, so a temp repo of documents / data
// files exercises the real walk-time gate.
// newAssetTestRegistry registers the code + asset extractors the content
// admission gates classify against.
func newAssetTestRegistry() *parser.Registry {
	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	reg.Register(languages.NewTextExtractor())
	reg.Register(languages.NewPDFExtractor())
	reg.Register(languages.NewPptxExtractor())
	reg.Register(languages.NewXlsxExtractor())
	reg.Register(languages.NewDataAssetExtractor())
	reg.Register(languages.NewImageAssetExtractor())
	return reg
}

// bucketByKey finds an intake bucket by its extension key.
func bucketByKey(buckets []IntakeBucket, key string) (IntakeBucket, bool) {
	for _, b := range buckets {
		if b.Key == key {
			return b, true
		}
	}
	return IntakeBucket{}, false
}
