package graphview

import (
	"iter"

	"github.com/zzet/gortex/internal/graph"
)

var _ graph.OverlayOwnedIdentityLister = (*GenerationLayer)(nil)

// OwnedIdentities implements graph.OverlayOwnedIdentityLister: the sources
// whose out-edges an edge-source marker replaces, and the identities the
// generation carries at a covered path other than their own.
func (l *GenerationLayer) OwnedIdentities() iter.Seq[string] {
	return func(yield func(string) bool) {
		for id := range l.edgeSources {
			if !yield(id) {
				return
			}
		}
		for id := range l.claimedIDs {
			if !yield(id) {
				return
			}
		}
	}
}
