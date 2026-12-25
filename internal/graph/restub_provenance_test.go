package graph

import "testing"

// A link that a save has parked and that finds the same target again is as it was before,
// unless the pass has a stronger proof for it.
func TestRestoreRestubProvenance(t *testing.T) {
	type link struct {
		origin     string
		confidence float64
	}
	for name, tc := range map[string]struct{ before, found, after link }{
		"a guess without an origin":           {link{"", 0}, link{OriginTextMatched, 0}, link{"", 0}},
		"found with more confidence":          {link{"", 0.3}, link{OriginTextMatched, 0.5}, link{"", 0.3}},
		"a guess that says so":                {link{OriginTextMatched, 0.5}, link{"", 0}, link{OriginTextMatched, 0.5}},
		"a proof, found by a guess":           {link{OriginLSPResolved, 1}, link{OriginTextMatched, 0.5}, link{OriginLSPResolved, 1}},
		"a guess, found by a proof":           {link{OriginTextMatched, 0.5}, link{OriginASTResolved, 0.9}, link{OriginASTResolved, 0.9}},
		"without an origin, found by a proof": {link{"", 0}, link{OriginASTResolved, 0.9}, link{OriginASTResolved, 0.9}},
	} {
		t.Run(name, func(t *testing.T) {
			e := &Edge{From: "use.py::use", To: "area.py::area", Kind: EdgeCalls, Origin: tc.before.origin, Confidence: tc.before.confidence}
			StashRestubProvenance(e)
			e.To, e.Origin, e.Confidence = "area.py::area", tc.found.origin, tc.found.confidence
			RestoreRestubProvenance(e)
			if got := (link{e.Origin, e.Confidence}); got != tc.after {
				t.Fatalf("got %+v, want %+v", got, tc.after)
			}
			if HasRestubProvenance(e) {
				t.Fatal("the note of the save is still there")
			}
		})
	}
}
