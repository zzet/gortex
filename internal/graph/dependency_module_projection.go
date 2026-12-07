package graph

import (
	"iter"
	"strings"
)

// DependencyModuleIdentitySequencer streams dependency contract identities
// from the dep:: ID range without enumerating unrelated contracts.
type DependencyModuleIdentitySequencer interface {
	DependencyModuleIdentitiesSeq() iter.Seq[RepoNodeIdentity]
}

// DependencyModuleIdentitiesSeq selects only dependency contracts, without
// enumerating unrelated contracts when the store supports a bounded projection.
func DependencyModuleIdentitiesSeq(s Store) iter.Seq[RepoNodeIdentity] {
	if seq, ok := s.(DependencyModuleIdentitySequencer); ok {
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
