package mcp

import (
	"context"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/reach"
)

const (
	changeMaxCandidates = 8
	changeLocalizeCap   = 8 * time.Second
	changeLocalizeShare = 0.4
	// changeMaxCandidateSignature is how much of a signature is shown to tell
	// candidates apart.
	changeMaxCandidateSignature = 240
)

// changeCandidate is a declaration the intent may be about. It is a
// suggestion: the caller confirms one by naming its id in a refresh.
type changeCandidate struct {
	Rank      int    `json:"rank"`
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	File      string `json:"file"` // repository-relative
	Line      int    `json:"line"`
	Signature string `json:"signature,omitempty"`
	// Evidence says why task exploration ranked it.
	Evidence string `json:"evidence"`
}

// localize suggests targets for a plan that names none. It ranks with task
// exploration, but records nothing in the session and confirms nothing.
func (r *changeRun) localize(ctx context.Context, report *changeReport) error {
	if !r.localizing {
		return nil
	}
	entry := changeCoverage{Check: "localization", Unit: "candidates", State: changeCovered,
		Detail: "suggestions from the intent, not confirmed targets"}
	if r.st.Candidates == nil {
		if r.s.changeToolBlocked(ctx, "explore") {
			entry.State, entry.Final = changeUnsure, true
			entry.Detail = "the tool policy of this session blocks task exploration; name the targets"
			r.cover(entry)
			return nil
		}
		phase, cancel := r.budget.phaseContext(ctx, changeLocalizeCap, changeLocalizeShare)
		defer cancel()
		found, err := r.s.changeCandidates(phase, r.reader, r.st.Binding, r.st.Intent)
		switch {
		case softExpired(phase, ctx):
			entry.State, entry.WaitingHelps = changePartial, true
			entry.Detail = "ran out of time; name the targets, or refresh to search again"
			r.cover(entry)
			return nil
		case err != nil:
			return err
		}
		r.st.Candidates = found
	}
	entry.Processed, entry.Total = len(r.st.Candidates), changeTotal(len(r.st.Candidates))
	r.cover(entry)
	report.Candidates = r.st.Candidates
	return nil
}

// changeCandidates returns the declarations of the bound repository that task
// exploration ranks for intent, best first. Every id is one a target can have.
func (s *Server) changeCandidates(ctx context.Context, reader graph.Reader, b changeBinding, intent string) ([]changeCandidate, error) {
	req := mcp.CallToolRequest{}
	req.Params.Name = "explore"
	if b.RepoPrefix != "" {
		req.Params.Arguments = map[string]any{"repo": b.RepoPrefix}
	}
	out := []changeCandidate{}
	selection, refusal, err := s.selectExploreTargets(ctx, req, intent, false, exploreDefaultMaxSymbols, nil)
	if err != nil {
		return nil, err
	}
	if refusal != nil {
		// Only the scope can refuse, and the record was bound inside it.
		return out, nil
	}
	evidence := make(map[string]string)
	for _, entry := range exploreAnswerDraft(intent, selection.targets) {
		if entry.node != nil {
			evidence[entry.node.ID] = entry.evidence
		}
	}
	seen := make(map[string]bool)
	for _, target := range selection.targets {
		n := target.node
		if len(out) == changeMaxCandidates {
			break
		}
		if n == nil || seen[n.ID] || n.RepoPrefix != b.RepoPrefix || n.Kind == graph.KindFile ||
			reach.IsImpactBinding(n.Kind) || reader.GetNode(n.ID) == nil || !s.nodeInSessionScope(ctx, n) {
			continue
		}
		seen[n.ID] = true
		signature, _ := n.Meta["signature"].(string)
		why := evidence[n.ID]
		if why == "" {
			why = "ranked for the intent"
		}
		out = append(out, changeCandidate{Rank: len(out) + 1, ID: n.ID, Kind: string(n.Kind),
			File: analysis.RepoRelPath(b.RepoPrefix, n.FilePath, analysis.GraphKeyedPath), Line: n.StartLine,
			Signature: truncateOneLine(signature, changeMaxCandidateSignature), Evidence: why})
	}
	return out, nil
}
