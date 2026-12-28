package store_sqlite_test

import (
	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func init() {
	store_sqlite.PacedLeidenScan = func(s *store_sqlite.Store, editing func() bool) {
		analysis.DetectCommunitiesLeidenIncrementalPaced(s, nil, analysis.NewPace(editing))
	}
}
