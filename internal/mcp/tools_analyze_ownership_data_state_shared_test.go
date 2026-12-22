package mcp

import (
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// addBlameNodeInRepo is addBlameNode with an explicit repo prefix, for the
// multi-repo cases where the caveat has to name WHICH repository is missing
// data rather than only reporting that some are. An empty email and zero
// timestamp produce an indexed symbol with no authorship at all.
func addBlameNodeInRepo(g graph.Store, repo, id, file, email string, ts int64) {
	n := &graph.Node{
		ID:         id,
		Kind:       graph.KindFunction,
		Name:       id,
		FilePath:   file,
		StartLine:  1,
		EndLine:    1,
		RepoPrefix: repo,
	}
	if email != "" || ts != 0 {
		n.Meta = map[string]any{
			"last_authored": map[string]any{"email": email, "timestamp": ts},
		}
	}
	g.AddNode(n)
}

func ownershipDataStateOf(t *testing.T, out map[string]any) map[string]any {
	t.Helper()
	state, ok := out["data_state"].(map[string]any)
	if !ok {
		t.Fatalf("no data_state on the answer: %+v", out)
	}
	return state
}
