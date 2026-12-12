package mcp

import (
	"math"
	"strings"

	"github.com/zzet/gortex/internal/indexer"
)

// applyIndexHealthWorkspaceStamps reports repositories whose nodes still carry
// the workspace or project they had before a workspace change. Lookups scoped
// to the new workspace miss those nodes, so most of the repo's files look
// absent while the file, node and edge counts are all intact — a state every
// other health signal reads as complete. Health names the repos, lowers the
// score by the share of files they hold, and says the index is not complete
// until the re-stamp lands.
//
// It runs on the live refresh, not the cached baseline: the state is cheap to
// read and changes as soon as a reload or a re-index finishes.
//
// status stays as it is, ready included, even for a failed re-stamp: the
// index still serves every other repository and every unscoped read, and the
// affected repos are named here. index_complete and health_score carry the
// incompleteness.
func (s *Server) applyIndexHealthWorkspaceStamps(result map[string]any) {
	if s == nil || s.multiIndexer == nil {
		return
	}
	stamps := s.multiIndexer.WorkspaceStamps()
	if len(stamps) == 0 {
		return
	}
	rows := make([]map[string]any, 0, len(stamps))
	affected := 0
	labels := make([]string, 0, len(stamps))
	advice := map[string]bool{}
	for _, st := range stamps {
		rows = append(rows, map[string]any{
			"repo":      st.Repo,
			"state":     st.State,
			"workspace": st.Workspace,
			"project":   st.Project,
			"files":     st.Files,
		})
		affected += st.Files
		labels = append(labels, st.Repo+" ("+st.State+")")
		advice[st.State] = true
	}
	result["workspace_stamps"] = rows
	result["index_complete"] = false

	// The share of files the mis-stamped repos hold is what lookups miss.
	// Never 100 while any repo is listed, even when its file count is unknown.
	ceiling := 99.9
	if total, _ := result["total_detected"].(int); total > 0 && affected > 0 {
		ceiling = min(ceiling, math.Floor(float64(max(total-affected, 0))/float64(total)*1000)/10)
	}
	if score, ok := result["health_score"].(float64); ok {
		result["health_score"] = min(score, ceiling)
	}

	msg := "Workspace stamps are out of date for " + strings.Join(labels, ", ") + ": their nodes still carry the " +
		"workspace or project they had before a workspace change, so file and symbol lookups in the new workspace " +
		"miss most of their files."
	if advice[indexer.WorkspaceStampPending] {
		msg += " `pending`: the daemon has not re-stamped them yet; `gortex daemon reload` (or a restart) starts it."
	}
	if advice[indexer.WorkspaceStampRestamping] {
		msg += " `restamping`: a full re-index of each is re-stamping it now."
	}
	if advice[indexer.WorkspaceStampFailed] {
		// Not reindex_repository: in multi-repo mode it is the mtime-skipping
		// incremental pass, which neither re-stamps unchanged files nor clears
		// the pending mark. A reload re-runs the full re-stamp of pending repos.
		msg += " `failed`: the re-stamp re-index failed; fix the cause shown in the daemon log, then run " +
			"`gortex daemon reload` (or restart), which re-indexes the repository in full."
	}
	recommendation, _ := result["recommendation"].(string)
	result["recommendation"] = strings.TrimSpace(msg + " " + recommendation)
}
