package languages

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestJSONExtractor_Basics(t *testing.T) {
	src := []byte(`{
  "name": "gortex",
  "version": "0.9.1",
  "scripts": {
    "build": "go build ./...",
    "test": "go test ./..."
  }
}
`)
	e := NewJSONExtractor()
	require.Equal(t, "json", e.Language())

	res, err := e.Extract("package.json", src)
	require.NoError(t, err)
	require.NotEmpty(t, res.Nodes)
	assert.Equal(t, 9, res.Nodes[0].EndLine)

	var gotName, gotVersion, gotScripts, gotBuildLeak bool
	for _, n := range res.Nodes {
		if n.Kind != graph.KindVariable {
			continue
		}
		switch n.Name {
		case "name":
			gotName = true
		case "version":
			gotVersion = true
		case "scripts":
			gotScripts = true
		case "build":
			// Nested keys should NOT be extracted.
			gotBuildLeak = true
		}
	}
	assert.True(t, gotName)
	assert.True(t, gotVersion)
	assert.True(t, gotScripts)
	assert.False(t, gotBuildLeak, "nested keys must not be extracted")
}

func TestJSONExtractor_EmptyInput(t *testing.T) {
	res, err := NewJSONExtractor().Extract("e.json", []byte(""))
	require.NoError(t, err)
	require.Len(t, res.Nodes, 1)
	assert.Equal(t, graph.KindFile, res.Nodes[0].Kind)
	assert.Equal(t, 1, res.Nodes[0].EndLine)
}

func TestJSONExtractor_LineCountingDoesNotCopySource(t *testing.T) {
	extractor := NewJSONExtractor()
	small := []byte("\n")
	large := bytes.Repeat([]byte("\n"), 1<<20)

	smallAllocs := testing.AllocsPerRun(5, func() {
		_, err := extractor.Extract("small.json", small)
		require.NoError(t, err)
	})
	largeAllocs := testing.AllocsPerRun(5, func() {
		_, err := extractor.Extract("large.json", large)
		require.NoError(t, err)
	})

	assert.LessOrEqual(t, largeAllocs, smallAllocs+1,
		"line counting allocations must not scale with source size")
}

func TestJSONExtractor_NestedValuesDoNotAllocateStrings(t *testing.T) {
	extractor := NewJSONExtractor()
	small := []byte(`{"items":["value"]}`)
	large := append([]byte(`{"items":[`), bytes.Repeat([]byte(`"value",`), 1<<15)...)
	large = append(large, []byte(`null]}`)...)

	smallAllocs := testing.AllocsPerRun(5, func() {
		_, err := extractor.Extract("small.json", small)
		require.NoError(t, err)
	})
	largeAllocs := testing.AllocsPerRun(5, func() {
		_, err := extractor.Extract("large.json", large)
		require.NoError(t, err)
	})

	assert.LessOrEqual(t, largeAllocs, smallAllocs+1,
		"nested JSON values must remain byte windows rather than allocated strings")
}

func TestJSONExtractor_JSON5BareAndSingleQuotedKeys(t *testing.T) {
	src := []byte(`{
  // JSON5
  unquoted: 1,
  'single': 2,
  "double": 3,
  $dollar_1: 4,
  café: 5,
  true: 6,
  nested: { inner: 7, 'inner2': 8 },
  list: [ { inList: 9 } ],
  text: 'a: b, "c": {',
  other: 'it\'s [',
  hex: 0xFF,
  exp: 1e5,
  last: null,
}
`)
	res, err := NewJSONExtractor().Extract("config.json5", src)
	require.NoError(t, err)

	lines := map[string]int{}
	for _, n := range nodesOfKind(res.Nodes, graph.KindVariable) {
		lines[n.Name] = n.StartLine
	}
	assert.Equal(t, map[string]int{
		"unquoted": 3, "single": 4, "double": 5, "$dollar_1": 6, "café": 7,
		"true": 8, "nested": 9, "list": 10, "text": 11, "other": 12,
		"hex": 13, "exp": 14, "last": 15,
	}, lines)
	assert.Equal(t, 17, res.Nodes[0].EndLine)
}

func TestJSONExtractor_StrictJSONUnchanged(t *testing.T) {
	src := []byte(`{"a": "x", "b": [1, true, null], "c": {"d": 1}}`)
	res, err := NewJSONExtractor().Extract("data.json", src)
	require.NoError(t, err)

	var names []string
	for _, n := range nodesOfKind(res.Nodes, graph.KindVariable) {
		names = append(names, n.Name)
	}
	assert.Equal(t, []string{"a", "b", "c"}, names)
}
