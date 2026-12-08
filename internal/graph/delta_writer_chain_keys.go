package graph

import "iter"

// OverlayOwnedIdentityLister is a layer that lists every identity it speaks
// for beyond its covered paths, its removal markers and its detached nodes:
// the sources whose lower out-edges it replaces or claims, and the identities
// it claims at a covered path other than their own. With the paths and those
// three, the list is everything the layer's ownership predicates
// (CoversNodeID, OwnsNodeIdentity, OwnsOutEdges) and edge claims answer true
// for.
type OverlayOwnedIdentityLister interface {
	OwnedIdentities() iter.Seq[string]
}

var (
	_ OverlayOwnedIdentityLister = (*OverlayLayer)(nil)
	_ OverlayOwnedIdentityLister = (*deltaLayer)(nil)
)

// OwnedIdentities implements OverlayOwnedIdentityLister: an in-memory layer
// speaks for its nodes and removal markers alone.
func (l *OverlayLayer) OwnedIdentities() iter.Seq[string] {
	return func(func(string) bool) {}
}

// OwnedIdentities implements OverlayOwnedIdentityLister: the claimed sources
// and the sources the delta claims single edges of.
func (l *deltaLayer) OwnedIdentities() iter.Seq[string] {
	l.mu.RLock()
	ids := make([]string, 0, len(l.claimed)+len(l.edgeClaims))
	for id := range l.claimed {
		ids = append(ids, id)
	}
	for id := range l.edgeClaims {
		ids = append(ids, id)
	}
	l.mu.RUnlock()
	return func(yield func(string) bool) {
		for _, id := range ids {
			if !yield(id) {
				return
			}
		}
	}
}

// IdentityPathKey is the path key an identity is listed under by
// PathKeysAboveChain: its file, or the identity itself when it names none.
func IdentityPathKey(id string) string { return deltaPathKey(id) }

// PathKeysAboveChain lists the path keys the layers from the split up (the
// chain's and the delta's own) speak for: the paths they cover, and the path
// keys (IdentityPathKey) of the identities they remove, carry outside those
// paths, or own and claim edges of. A lower edge none of whose recorded path,
// source key or target key is listed is visible above the chain
// (EdgeVisibleAboveChain), and the nodes at its endpoints are the kept part's.
// ok is false when there is no split or a layer above it cannot list what it
// owns (OverlayOwnedIdentityLister).
func (dw *DeltaWriter) PathKeysAboveChain() (map[string]struct{}, bool) {
	s := dw.stack()
	k, ok := dw.overlaySplit(s)
	if !ok {
		return nil, false
	}
	out := make(map[string]struct{})
	for _, l := range s.layers[k:] {
		owned, ok := l.(OverlayOwnedIdentityLister)
		if !ok {
			return nil, false
		}
		for _, p := range l.FilePaths() {
			out[p] = struct{}{}
		}
		for id := range l.RemovedIDs() {
			out[deltaPathKey(id)] = struct{}{}
		}
		for n := range detachedNodesOf(l) {
			if n != nil {
				out[n.FilePath] = struct{}{}
				out[deltaPathKey(n.ID)] = struct{}{}
			}
		}
		for id := range owned.OwnedIdentities() {
			out[deltaPathKey(id)] = struct{}{}
		}
	}
	delete(out, "")
	return out, true
}
