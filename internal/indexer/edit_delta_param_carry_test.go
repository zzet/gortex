//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

func TestUnchangedLocalArgumentReplayRequiresFreshBindingEvidence(t *testing.T) {
	const path = "repo/prod/producers.go"
	owner := &graph.Node{ID: path + "::Apply", Kind: graph.KindFunction, FilePath: path, Name: "Apply"}
	param := &graph.Node{ID: owner.ID + "#param:v", Kind: graph.KindParam}
	prior := &graph.Edge{
		From: "repo/unresolved::Limit", To: param.ID, Kind: graph.EdgeArgOf, FilePath: path, Line: 51,
		Origin: graph.OriginASTResolved, Confidence: 0.92,
		Meta: map[string]any{"arg_position": 1, "resolution": "scope"},
	}
	proof := fileDeltaFingerprints{metadata: "old metadata", semantic: "old semantics"}
	for _, tc := range []struct {
		name      string
		rawTarget string
		proof     fileDeltaFingerprints
		want      bool
	}{
		{name: "unchanged local call", rawTarget: "unresolved::Apply", proof: proof, want: true},
		{name: "removed call", proof: proof},
		{name: "same-line receiver replacement", rawTarget: "unresolved::*.Apply", proof: proof},
		{name: "same-line package replacement", rawTarget: "unresolved::extern::example.org/other::Apply", proof: proof},
		{name: "changed extraction", rawTarget: "unresolved::Apply", proof: fileDeltaFingerprints{metadata: "new metadata", semantic: "new semantics"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := &parser.ExtractionResult{Nodes: []*graph.Node{owner}}
			raw := *prior
			raw.To = tc.rawTarget
			raw.Origin, raw.Confidence = graph.OriginASTInferred, 0
			raw.Meta = map[string]any{"arg_position": 1}
			if raw.To != "" {
				result.Edges = []*graph.Edge{&raw}
			}
			stage := &incrementalBatchStage{
				graphPath: path, storedGraph: proof, result: result,
				probe: fileDeltaProbe{fingerprints: tc.proof},
			}
			var replay unchangedLocalArgumentReplay
			got := replay.bind(stage, param, prior)
			if tc.want && (got == nil || got.From != raw.From || got.To != param.ID || got == prior || got == &raw) {
				t.Fatalf("bound row = %+v, want a fresh row into %s", got, param.ID)
			}
			if tc.want && (got.Origin != prior.Origin || got.Confidence != prior.Confidence || got.Meta["resolution"] != "scope") {
				t.Fatalf("bound row lost resolver provenance: %+v", got)
			}
			if !tc.want && got != nil {
				t.Fatalf("obsolete binding returned: %+v", got)
			}
			if raw.To != tc.rawTarget {
				t.Fatalf("fresh extraction mutated: target %q, want %q", raw.To, tc.rawTarget)
			}
		})
	}
}
