package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/resolver"
)

func TestABAPExtractor_Basics(t *testing.T) {
	src := []byte(`REPORT zdemo_report.

INCLUDE zdemo_top.

CLASS zcl_demo DEFINITION.
  PUBLIC SECTION.
    METHODS: greet.
ENDCLASS.

CLASS zcl_demo IMPLEMENTATION.
  METHOD greet.
    WRITE 'hi'.
  ENDMETHOD.
ENDCLASS.

FORM calculate.
  WRITE 'calc'.
ENDFORM.
`)
	e := NewABAPExtractor()
	require.Equal(t, "abap", e.Language())

	res, err := e.Extract("zdemo.abap", src)
	require.NoError(t, err)

	var gotClass, gotGreet, gotForm, gotReport bool
	for _, n := range res.Nodes {
		switch n.Name {
		case "zcl_demo":
			gotClass = n.Kind == graph.KindType
		case "greet":
			gotGreet = n.Kind == graph.KindMethod
		case "calculate":
			gotForm = n.Kind == graph.KindFunction
		case "zdemo_report":
			gotReport = n.Kind == graph.KindVariable
		}
	}
	var gotImport bool
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeImports && ed.To == "unresolved::import::zdemo_top" {
			gotImport = true
		}
	}
	assert.True(t, gotClass)
	assert.True(t, gotGreet)
	assert.True(t, gotForm)
	assert.True(t, gotReport)
	assert.True(t, gotImport)
}

func TestABAPExtractor_EmptyInput(t *testing.T) {
	res, err := NewABAPExtractor().Extract("e.abap", []byte(""))
	require.NoError(t, err)
	require.Len(t, res.Nodes, 1)
	assert.Equal(t, graph.KindFile, res.Nodes[0].Kind)
}

func TestABAPExtractor_FormBodyCalls(t *testing.T) {
	const path = "forms.abap"
	src := []byte("FORM run.\n  PERFORM emit.\nENDFORM.\" run\n")
	result, err := NewABAPExtractor().Extract(path, src)
	require.NoError(t, err)
	g := graph.New()
	g.AddBatch(result.Nodes, result.Edges)
	form := g.GetNode(path + "::run")
	require.NotNil(t, form)
	assert.Equal(t, 3, form.EndLine)
	calls := g.GetOutEdges(form.ID)
	require.Len(t, calls, 1)
	assert.Equal(t, graph.EdgeCalls, calls[0].Kind)
	assert.Equal(t, "unresolved::emit", calls[0].To)
	assert.Equal(t, 2, calls[0].Line)
}

func TestABAPExtractor_ReportEventCallsFormInOtherInclude(t *testing.T) {
	g := graph.New()
	for path, src := range map[string]string{
		"zdemo.abap": "REPORT zdemo.\nINCLUDE ZEVENTS.\nINCLUDE zforms.",
		"events/zevents.abap": `END-OF-SELECTION.
* PERFORM skipped.
  WRITE 'text: PERFORM skipped'. " PERFORM skipped.
  PERFORM finish.
`,
		"forms/zforms.abap": "FORM finish.\nENDFORM.",
		"other/decoy.abap":  "FORM finish.\nENDFORM.",
	} {
		result, err := NewABAPExtractor().Extract(path, []byte(src))
		require.NoError(t, err)
		g.AddBatch(result.Nodes, result.Edges)
	}
	resolver.New(g).ResolveAll()
	var calls []*graph.Edge
	for _, edge := range g.GetOutEdges("events/zevents.abap") {
		if edge.Kind == graph.EdgeCalls {
			calls = append(calls, edge)
		}
	}
	require.Len(t, calls, 1)
	assert.Equal(t, "forms/zforms.abap::finish", calls[0].To)
	assert.Equal(t, 4, calls[0].Line)
}

func TestABAPExtractor_ExternalCallsDoNotUseLocalFormScope(t *testing.T) {
	src := []byte("START-OF-SELECTION.\n  PERFORM emit IN PROGRAM other.\n  CALL FUNCTION 'emit'.")
	result, err := NewABAPExtractor().Extract("events.abap", src)
	require.NoError(t, err)
	require.Len(t, result.Edges, 2)
	for _, call := range result.Edges {
		assert.Equal(t, graph.EdgeCalls, call.Kind)
		assert.Equal(t, "unresolved::emit", call.To)
		assert.NotContains(t, call.Meta, "abap_perform")
	}
}
