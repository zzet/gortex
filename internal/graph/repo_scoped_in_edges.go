package graph

// RepoScopedInEdgeReader reads the incoming edges of ids whose source node
// belongs to one of repos; the empty prefix names unowned nodes. An edge whose
// source has no node is left out. Only the repository narrow applies here, so
// a caller with a workspace or project boundary still checks each source.
//
// It serves targets that every repository shares, such as the bare
// `unresolved::<name>` placeholders: an ordinary incoming read returns every
// repository's call sites, which a scoped caller then drops one by one.
//
// handled is false when the reader cannot narrow the read, as when a wrapper's
// selected reader lacks it; the caller then reads every incoming edge.
type RepoScopedInEdgeReader interface {
	GetInEdgesByNodeIDsFromRepos(ids, repos []string) (rows map[string][]*Edge, handled bool, err error)
}

// InEdgesFromRepos is r.GetInEdgesByNodeIDs(ids) read through the
// RepoScopedInEdgeReader at the bottom of r, if there is one: a composed view
// applies its ownership rule to the narrowed rows as it does to the full ones.
// The narrow is best effort. A layer's own rows come whole, and a bottom that
// cannot narrow returns every repository's, so a caller still checks sources.
func InEdgesFromRepos(r Reader, ids, repos []string) map[string][]*Edge {
	switch v := r.(type) {
	case *OverlaidView:
		return v.composeInEdges(ids, func(base Reader, ids []string) map[string][]*Edge {
			return InEdgesFromRepos(base, ids, repos)
		})
	case Unwrapper:
		if inner := v.Unwrap(); inner != nil {
			return InEdgesFromRepos(inner, ids, repos)
		}
	case RepoScopedInEdgeReader:
		if rows, handled, err := v.GetInEdgesByNodeIDsFromRepos(ids, repos); handled && err == nil {
			return rows
		}
	}
	return r.GetInEdgesByNodeIDs(ids)
}
