package analysis

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestAnalyzeImpactVueComponentFileLevelTestReferences(t *testing.T) {
	g := graph.New()

	vueCompID := "web/app/pages/payment/index.vue::index"
	g.AddNode(&graph.Node{
		ID:       "web/app/pages/payment/index.vue",
		Kind:     graph.KindFile,
		Name:     "web/app/pages/payment/index.vue",
		FilePath: "web/app/pages/payment/index.vue",
		Language: "vue",
	})
	g.AddNode(&graph.Node{
		ID:       vueCompID,
		Kind:     graph.KindType,
		Name:     "index",
		FilePath: "web/app/pages/payment/index.vue",
		Language: "vue",
		Meta:     map[string]any{"component": true, "exported": true},
	})
	specFileID := "web/app/pages/payment/tests/index.spec.ts"
	g.AddNode(&graph.Node{
		ID:       specFileID,
		Kind:     graph.KindFile,
		Name:     specFileID,
		FilePath: specFileID,
		Language: "typescript",
		Meta:     map[string]any{"test_runner": "vitest"},
	})
	// Module-level anonymous it('...', () => mount(PaymentPage)) reference from KindFile.
	g.AddEdge(&graph.Edge{
		From:       specFileID,
		To:         vueCompID,
		Kind:       graph.EdgeReferences,
		FilePath:   specFileID,
		Line:       14,
		Origin:     graph.OriginASTResolved,
		Confidence: 0.95,
		Meta:       map[string]any{"ref_context": "vue_import", "template_name": "PaymentPage"},
	})

	impact := AnalyzeImpactContext(context.Background(), g, []string{vueCompID}, nil, nil)
	require.Equal(t, []string{specFileID}, impact.TestFiles)
	require.Empty(t, impact.ByDepth[1], "file-level EdgeReferences must not inflate ByDepth")
	require.Equal(t, RiskLow, impact.Risk)
	require.Equal(t, "0 direct dependents, 0 indirect dependents, 0 total affected, 1 test file, risk: LOW", impact.Summary)

	// Non-Vue type-only file references (`import type { Foo }`) must NOT pull
	// KindFile into TestFiles or ByDepth.
	tsTypeID := "web/app/types/payment.ts::PaymentMethod"
	g.AddNode(&graph.Node{
		ID:       tsTypeID,
		Kind:     graph.KindInterface,
		Name:     "PaymentMethod",
		FilePath: "web/app/types/payment.ts",
		Language: "typescript",
	})
	g.AddEdge(&graph.Edge{
		From:     specFileID,
		To:       tsTypeID,
		Kind:     graph.EdgeReferences,
		FilePath: specFileID,
		Line:     2,
		Origin:   graph.OriginASTResolved,
		Meta:     map[string]any{"ref_context": "import_type"},
	})
	tsImpact := AnalyzeImpactContext(context.Background(), g, []string{tsTypeID}, nil, nil)
	require.Empty(t, tsImpact.TestFiles)
	require.Empty(t, tsImpact.ByDepth[1])
}

func TestIncludeFileImporterTestsContext(t *testing.T) {
	g := graph.New()

	targetFile := "web/app/pages/payment/index.vue"
	compID := targetFile + "::index"
	specA := "web/app/pages/payment/tests/index.spec.ts"
	specB := "web/app/pages/payment/tests/card-action-layout.spec.ts"
	nonTestImporter := "web/app/layouts/checkout.vue"

	g.AddNode(&graph.Node{ID: targetFile, Kind: graph.KindFile, Name: targetFile, FilePath: targetFile, Language: "vue"})
	g.AddNode(&graph.Node{ID: compID, Kind: graph.KindType, Name: "index", FilePath: targetFile, Language: "vue", Meta: map[string]any{"component": true}})
	g.AddNode(&graph.Node{ID: specA, Kind: graph.KindFile, Name: specA, FilePath: specA, Language: "typescript"})
	g.AddNode(&graph.Node{ID: specB, Kind: graph.KindFile, Name: specB, FilePath: specB, Language: "typescript"})
	g.AddNode(&graph.Node{ID: nonTestImporter, Kind: graph.KindFile, Name: nonTestImporter, FilePath: nonTestImporter, Language: "vue"})

	g.AddEdge(&graph.Edge{From: specA, To: targetFile, Kind: graph.EdgeImports, FilePath: specA, Line: 2})
	g.AddEdge(&graph.Edge{From: specB, To: targetFile, Kind: graph.EdgeImports, FilePath: specB, Line: 3})
	g.AddEdge(&graph.Edge{From: nonTestImporter, To: targetFile, Kind: graph.EdgeImports, FilePath: nonTestImporter, Line: 4})

	impact := AnalyzeImpactContext(context.Background(), g, []string{compID}, nil, nil)
	require.Empty(t, impact.TestFiles)

	IncludeFileImporterTestsContext(context.Background(), g, impact, targetFile)
	require.Equal(t, []string{specB, specA}, impact.TestFiles)
	require.Empty(t, impact.ByDepth[1])
	require.Equal(t, RiskLow, impact.Risk)
	require.True(t, strings.Contains(impact.Summary, "2 test files"), impact.Summary)
}
