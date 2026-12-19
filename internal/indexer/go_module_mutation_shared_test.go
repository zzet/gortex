package indexer

import (
	"iter"

	"github.com/zzet/gortex/internal/graph"
)

type goModuleRetryScanStore struct {
	goModulePublishScanCountingStore
	definitions int
}

func (s *goModuleRetryScanStore) RepoNodeIdentitiesSeq(repos []string, kinds ...graph.NodeKind) iter.Seq[graph.RepoNodeIdentity] {
	s.definitions++
	return graph.RepoNodeIdentitiesSeq(s.Store, repos, kinds...)
}
