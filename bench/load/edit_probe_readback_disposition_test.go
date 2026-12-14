package main

import (
	"testing"
	"time"
)

func TestEditProbeConcurrentCommitWitness(t *testing.T) {
	origin := time.Unix(1000, 0)
	at := func(ms int) time.Time { return origin.Add(time.Duration(ms) * time.Millisecond) }
	sent, received := at(100), at(200)
	candidates := []editProbeCommitCandidate{
		{ordinal: 1, editor: 1, target: "repo\x00a.go", editWrite: at(20), acknowledged: at(150), commitSeq: 9, receipt: "r1"}, // ACK lands inside the read
		{ordinal: 2, editor: 2, target: "repo\x00a.go", editWrite: at(190), acknowledged: at(400), commitSeq: 10},              // in flight at receive
		{ordinal: 3, editor: 3, target: "repo\x00a.go", editWrite: at(10), acknowledged: at(90), commitSeq: 8},                 // acknowledged before send
		{ordinal: 4, editor: 4, target: "repo\x00b.go", editWrite: at(110), acknowledged: at(120), commitSeq: 11},              // another file
		{ordinal: 5, editor: 0, target: "repo\x00a.go", editWrite: at(50), acknowledged: at(160), commitSeq: 12},               // the reading edit itself
		{ordinal: 6, editor: 6, target: "repo\x00a.go", editWrite: at(250), acknowledged: at(300), commitSeq: 13},              // sent after receive
		{ordinal: 7, editor: 7, target: "repo\x00a.go", editWrite: at(30)},                                                     // never acknowledged
	}
	got := editProbeCommitWitnessFor(5, "repo\x00a.go", sent, received, origin, candidates)
	if got.State != "observed" || len(got.Commits) != 3 {
		t.Fatalf("witness = %+v", got)
	}
	first, second, third := got.Commits[0], got.Commits[1], got.Commits[2]
	if first.Ordinal != 1 || !first.ACKInWindow || first.CommitSeq != 9 || first.Receipt != "r1" || first.ACKNS == nil || *first.ACKNS != int64(150*time.Millisecond) {
		t.Fatalf("ACK inside the read window not witnessed: %+v", first)
	}
	if second.Ordinal != 2 || second.ACKInWindow || second.EditWriteNS == nil || *second.EditWriteNS != int64(190*time.Millisecond) {
		t.Fatalf("in-flight edit not witnessed apart from an in-window ACK: %+v", second)
	}
	if third.Ordinal != 7 || third.ACKInWindow || third.ACKNS != nil {
		t.Fatalf("unacknowledged overlapping edit invented an ACK: %+v", third)
	}
	if none := editProbeCommitWitnessFor(5, "repo\x00b.go", at(130), at(140), origin, candidates); none.State != "none_observed" || len(none.Commits) != 0 {
		t.Fatalf("no overlap became a witness: %+v", none)
	}
	for _, window := range [][2]time.Time{{{}, received}, {sent, {}}, {received, sent}} {
		if got := editProbeCommitWitnessFor(5, "repo\x00a.go", window[0], window[1], origin, candidates); got.State != "unavailable" || len(got.Commits) != 0 {
			t.Fatalf("missing read window became a witness: %+v", got)
		}
	}
}

// A wrong answer that claims an exact view with no pending label and no
// concurrent same-file commit is a stale read presented as current. Labelled
// pending answers, refusals, correct answers and reads that raced another
// commit to the same file are not.
func TestMarkExactClaimedIncorrect(t *testing.T) {
	view := "worktree:c1"
	exact, inexact := true, false
	none := &editProbeCommitWitness{State: "none_observed"}
	observed := &editProbeCommitWitness{State: "observed", Commits: []editProbeConcurrentCommit{{Ordinal: 2}}}
	answer := func(correct bool, isExact *bool, freshness string, witness *editProbeCommitWitness) editProbeReadback {
		return editProbeReadback{Kind: "source", Correct: correct, ConcurrentCommits: witness, Disposition: &editProbeReadbackDisposition{
			Kind: editProbeReadbackAnswer, RequestedView: view, ActualView: view, Exact: isExact, FreshnessState: freshness}}
	}
	refusal := editProbeReadback{Kind: "source", ConcurrentCommits: none, Disposition: &editProbeReadbackDisposition{
		Kind: editProbeReadbackTypedRefusal, ErrorCode: "file_view_pending", RequestedView: view, ActualView: view, Exact: &exact}}
	fallback := answer(false, &exact, "", none)
	fallback.Disposition.ActualView = "base"
	// The body of a deferred source read labels itself, with no freshness object.
	sourcePending := editProbeReadback{Kind: "source", ConcurrentCommits: none, Disposition: editProbeReadbackDispositionKind("source", nil,
		map[string]any{"id": "a.go::F", "source_state": "pending", "source_reason": "external_write", "complete": false}, nil, nil)}
	sourcePending.Disposition.RequestedView, sourcePending.Disposition.ActualView, sourcePending.Disposition.Exact = view, view, &exact
	for name, tc := range map[string]struct {
		back editProbeReadback
		want int
	}{
		"exact unlabelled wrong":    {answer(false, &exact, "", none), 1},
		"exact claimed fresh wrong": {answer(false, &exact, "fresh", none), 1},
		"labelled pending":          {answer(false, &exact, "pending", none), 0},
		"source body pending":       {sourcePending, 0},
		"raced a same-file commit":  {answer(false, &exact, "", observed), 0},
		"attribution unavailable":   {answer(false, &exact, "", &editProbeCommitWitness{State: "unavailable"}), 0},
		"not exact":                 {answer(false, &inexact, "", none), 0},
		"another view answered":     {fallback, 0},
		"correct":                   {answer(true, &exact, "", none), 0},
		"typed refusal":             {refusal, 0},
	} {
		record := editProbeRecord{Readbacks: []editProbeReadback{tc.back}}
		markExactClaimedIncorrect(&record)
		if record.ExactClaimedIncorrect != tc.want || record.StaleClaimedFresh != (tc.want > 0) || (len(record.Errors) > 0) != (tc.want > 0) {
			t.Errorf("%s: count=%d stale=%v errors=%v, want count %d", name, record.ExactClaimedIncorrect, record.StaleClaimedFresh, record.Errors, tc.want)
		}
	}
	summary := summarizeEditProbe([]editProbeRecord{{Outcome: "diagnostic_failure", ExactClaimedIncorrect: 2}, {Outcome: "complete"}}, 1)
	if summary.ExactClaimedIncorrect != 2 {
		t.Errorf("summary exact_claimed_incorrect = %d, want 2", summary.ExactClaimedIncorrect)
	}
}
