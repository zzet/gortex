package crashpool

import (
	"bytes"
	"encoding/gob"
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

type fullExtractor struct{ result parser.ExtractionResult }

func (e fullExtractor) Language() string     { return "full" }
func (e fullExtractor) Extensions() []string { return []string{".full"} }
func (e fullExtractor) Extract(string, []byte) (*parser.ExtractionResult, error) {
	result := e.result
	return &result, nil
}

// A new field of an extraction result has to be carried to the daemon as well.
func TestResponseCarriesEveryResultField(t *testing.T) {
	full := parser.ExtractionResult{
		ParseChecked: true,
		ParseErrors:  2,
		Nodes:        []*graph.Node{{ID: "a"}},
		Edges:        []*graph.Edge{{From: "a", To: "b"}},
		ConstValues:  []parser.ConstValue{{NodeID: "a", FilePath: "f", Value: "v"}},
	}
	reg := parser.NewRegistry()
	reg.Register(fullExtractor{full})
	var pipe bytes.Buffer
	sent := serveOne(reg, extractRequest{Language: "full", RelPath: "f.full"})
	require.NoError(t, gob.NewEncoder(&pipe).Encode(&sent))
	var received extractResponse
	require.NoError(t, gob.NewDecoder(&pipe).Decode(&received))

	want, got := reflect.ValueOf(full), reflect.ValueOf(received)
	for i := range want.NumField() {
		name := want.Type().Field(i).Name
		if name == "Tree" { // memory of the C library, can't leave the process
			continue
		}
		require.False(t, want.Field(i).IsZero(), "%s: give it a value in this test", name)
		require.True(t, got.FieldByName(name).IsValid(), "%s doesn't come back from the worker", name)
		require.Equal(t, want.Field(i).Interface(), got.FieldByName(name).Interface(), name)
		_, returned := reflect.TypeFor[Result]().FieldByName(name)
		require.True(t, returned, "%s isn't in the pool's result", name)
	}
}
