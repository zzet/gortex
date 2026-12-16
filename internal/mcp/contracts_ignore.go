package mcp

import (
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/contracts"
)

// contractOrphanIgnorer returns a check for whether a contract ID is listed in
// the `.gortex/contracts-ignore.yaml` of the repository that owns it, so one
// repo's list never hides another repo's orphans. Each repo's file is read at
// most once per returned check, and afresh on the next request.
func (s *Server) contractOrphanIgnorer() func(repoPrefix, id string) bool {
	lists := map[string]*contracts.IgnoreList{}
	return func(repoPrefix, id string) bool {
		l, seen := lists[repoPrefix]
		if !seen {
			if root := s.repoRootFor(repoPrefix); root != "" {
				l = contracts.NewIgnoreList(config.LoadContractsIgnore(root))
			}
			lists[repoPrefix] = l
		}
		return l.Match(id)
	}
}

// withoutIgnoredOrphans drops the orphans their repo ignores and returns how
// many it dropped. The input slice is returned as is when nothing is dropped.
func withoutIgnoredOrphans(orphans []contracts.Contract, ignored func(repoPrefix, id string) bool) ([]contracts.Contract, int) {
	kept := make([]contracts.Contract, 0, len(orphans))
	for _, c := range orphans {
		if !ignored(c.RepoPrefix, c.ID) {
			kept = append(kept, c)
		}
	}
	if len(kept) == len(orphans) {
		return orphans, 0
	}
	return kept, len(orphans) - len(kept)
}
