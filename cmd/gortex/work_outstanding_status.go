package main

import (
	"github.com/zzet/gortex/internal/daemon"
)

// trackedPrefixFilter keeps the work-outstanding records of the repositories
// a status response lists. A response that lists none (the aggregate is not
// known yet) keeps every record: hiding an interrupted re-track because the
// repo table is unknown would read as "nothing outstanding".
func trackedPrefixFilter(tracked []daemon.TrackedRepoStatus) func(string) bool {
	if len(tracked) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(tracked))
	for _, repo := range tracked {
		if repo.Prefix != "" {
			set[repo.Prefix] = struct{}{}
		}
	}
	return func(prefix string) bool {
		_, ok := set[prefix]
		return ok
	}
}

// workOutstandingLines renders one status line per record, labelled by the
// repository (or "workspace" for the workspace record).
func workOutstandingLines(work []daemon.WorkOutstandingStatus) []string {
	lines := make([]string, 0, len(work))
	for _, w := range work {
		label := w.Prefix
		if label == "" {
			label = "workspace"
		}
		lines = append(lines, label+": "+w.Summary)
	}
	return lines
}
