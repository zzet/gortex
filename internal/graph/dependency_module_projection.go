package graph

import (
	"iter"
	"strings"
)

// DependencyModuleIdentitiesSeq selects only dependency contracts, without
// enumerating unrelated contracts when the store supports a bounded projection.
func DependencyModuleIdentitiesSeq(s Store) iter.Seq[RepoNodeIdentity] {
	if seq, ok := s.(interface {
		DependencyModuleIdentitiesSeq() iter.Seq[RepoNodeIdentity]
	}); ok {
		return seq.DependencyModuleIdentitiesSeq()
	}
	return func(yield func(RepoNodeIdentity) bool) {
		for node := range RepoNodeIdentitiesSeq(s, nil, KindContract) {
			if strings.HasPrefix(node.ID, "dep::") && !yield(node) {
				return
			}
		}
	}
}
