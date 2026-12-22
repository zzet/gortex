//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"strconv"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

func fingerprintFixture(count int) *parser.ExtractionResult {
	const path = "pkg/fixture.go"
	result := &parser.ExtractionResult{
		Nodes: []*graph.Node{{ID: path, Kind: graph.KindFile, FilePath: path, Language: "go"}},
	}
	// Exercise both multibyte framing and strings larger than the writer's
	// scratch space, along with empty fields and presentation metadata.
	signature := "func " + strings.Repeat("α", 180)
	for i := 0; i < count; i++ {
		name := "Symbol" + strconv.Itoa(i)
		id := path + "::" + name
		result.Nodes = append(result.Nodes, &graph.Node{
			ID: id, Name: name, Kind: graph.KindFunction, FilePath: path, Language: "go",
			StartLine: 300 + i, EndLine: 500 + i,
			Meta: map[string]any{"signature": signature, "doc": "adds a value", "generic": true},
		})
		result.Edges = append(result.Edges,
			&graph.Edge{From: path, To: id, Kind: graph.EdgeDefines, FilePath: path, Line: 300 + i},
			&graph.Edge{From: id, To: "unresolved::callee", Kind: graph.EdgeCalls, FilePath: path,
				Line: 400 + i, Confidence: 0.88, Context: signature, NameOnly: true},
		)
	}
	return result
}

func TestExtractionFingerprintEncoding(t *testing.T) {
	got, derived, ok := extractionFingerprints(fingerprintFixture(2))
	if !ok {
		t.Fatal("fixture could not be fingerprinted")
	}
	// Goldens from the original encoder. These digests are persisted, so a
	// change in encoding must be intentional, not a side effect of allocation work.
	want := fileDeltaFingerprints{
		rawEdges: "v1:21962a31bef7d1008b01e08f7c2c6bfc1f31984564a340e9d654fbfb52be4e93",
		semantic: "a8220c9171f94358fff60d0eef0c29e32511f8f21774362a062a7156e02f59ab",
		metadata: "8c09b5f87692370838d2dea19086fbbc863520bae096032df8a36cb2476ba0c0",
		core:     "a8220c9171f94358fff60d0eef0c29e32511f8f21774362a062a7156e02f59ab",
	}
	const emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	wantDerived := derivedFingerprints{
		declarations: "93e560fb53e45360881f2d4465f979278e9ed3d1df612a560e7eb15b80dd9bc6",
		imports:      emptySHA256,
		runtime:      "104ed83df4be679b74b2453a6f5757c948309a219a6bcff0c2b472a309efd17d",
		artifacts:    emptySHA256,
		hierarchy:    emptySHA256,
	}
	if got != want || derived != wantDerived {
		t.Fatalf("fingerprints = %+v\nderived = %+v", got, derived)
	}
}

func TestExtractionFingerprintCoreExcludesArtifacts(t *testing.T) {
	result := fingerprintFixture(2)
	before, _, ok := extractionFingerprints(result)
	if !ok || before.core != before.semantic {
		t.Fatalf("artifact-free fingerprints = %+v, valid %t", before, ok)
	}

	file := result.Nodes[0].ID
	artifact := file + "::documentation"
	result.Nodes = append(result.Nodes, &graph.Node{ID: artifact, Kind: graph.KindDoc, FilePath: file})
	result.Edges = append(result.Edges, &graph.Edge{From: file, To: artifact, Kind: graph.EdgeDefines, FilePath: file})
	after, _, ok := extractionFingerprints(result)
	if !ok || after.core != before.core || after.semantic == before.semantic {
		t.Fatalf("artifact must change only the semantic digest of this pair; before = %+v, after = %+v, valid %t", before, after, ok)
	}
}

func TestExtractionFingerprintPathlessEdgeOwnership(t *testing.T) {
	result := fingerprintFixture(2)
	edge := result.Edges[0]
	edge.FilePath = ""
	owned, _, ok := extractionFingerprints(result)
	if !ok || owned.rawEdges == "" {
		t.Fatalf("pathless edge with an owned source must retain its proof; got %+v, valid %t", owned, ok)
	}

	edge.From = "unresolved::external"
	unowned, _, ok := extractionFingerprints(result)
	if !ok || unowned.rawEdges != "" {
		t.Fatalf("pathless edge with an unknown source must not get a proof; got %+v, valid %t", unowned, ok)
	}
}

func BenchmarkExtractionFingerprints(b *testing.B) {
	result := fingerprintFixture(128)
	b.ReportAllocs()
	for b.Loop() {
		if _, _, ok := extractionFingerprints(result); !ok {
			b.Fatal("fixture could not be fingerprinted")
		}
	}
}
