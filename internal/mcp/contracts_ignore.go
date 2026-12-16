package mcp

import (
	"github.com/zzet/gortex/internal/contracts"
)

// contractOrphanIgnorer returns a check for whether a contract ID is listed
// under `contracts.ignore` in the .gortex.yaml of the repository that owns
// it, so one repo's list never hides another repo's orphans. Lists come from
// the config manager, which `gortex daemon reload` refreshes; each repo's list
// is compiled at most once per returned check. Without a config manager
// nothing is hidden.
func (s *Server) contractOrphanIgnorer() func(repoPrefix, id string) bool {
	lists := map[string]*contracts.IgnoreList{}
	return func(repoPrefix, id string) bool {
		l, seen := lists[repoPrefix]
		if !seen {
			if s.configManager != nil {
				l = contracts.NewIgnoreList(s.configManager.GetRepoConfig(repoPrefix).Contracts.Ignore)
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
