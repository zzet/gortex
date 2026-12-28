package daemon

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type callersController struct {
	Controller
	asked  SymbolCallersParams
	result SymbolCallersResult
}

func (c *callersController) SymbolCallers(_ context.Context, p SymbolCallersParams) (SymbolCallersResult, error) {
	c.asked = p
	return c.result, nil
}

func TestControlSymbolCallersDispatch(t *testing.T) {
	params := SymbolCallersParams{Path: "/r/a.go", Symbols: []CalledSymbol{{Receiver: "T", Name: "M"}}}
	raw, err := json.Marshal(params)
	require.NoError(t, err)
	want := SymbolCallersResult{Answered: true, Files: []CallingFile{
		{Symbol: params.Symbols[0], Path: "/r/b.go", Verified: []int{3, 9}},
	}}
	ctrl := &callersController{result: want}
	s := New(t.TempDir()+"/sock", "test", nil)
	s.Controller = ctrl
	req := ControlRequest{Kind: ControlSymbolCallers, Params: raw}

	resp := s.handleControl(context.Background(), nil, req)
	require.True(t, resp.OK, resp.ErrorMsg)
	assert.Equal(t, params, ctrl.asked)
	var got SymbolCallersResult
	require.NoError(t, json.Unmarshal(resp.Result, &got))
	assert.Equal(t, want, got)

	// A controller without the lookup refuses, and the hook stays silent.
	s.Controller = statusOnlyController{}
	resp = s.handleControl(context.Background(), nil, req)
	assert.False(t, resp.OK)
	assert.NotEmpty(t, resp.ErrorMsg)
}
