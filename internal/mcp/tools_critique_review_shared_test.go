package mcp

import (
	"encoding/json"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

// critiqueTestServer builds a minimal MCP server with a bare graph — enough to
// register and dispatch critique_review, which takes its findings from the
// `findings` argument and needs no working tree.
func critiqueTestServer(t *testing.T) *Server {
	t.Helper()
	g := graph.New()
	return NewServer(query.NewEngine(g), g, nil, nil, zap.NewNop(), nil)
}

// critiqueFindingsJSON is a three-finding prior-review payload in the same wire
// shape `review` / `review_pack` emit.
const critiqueFindingsJSON = `[
	{"rule":"nil-deref","severity":"error","category":"nil-deref","file":"app/svc.go","line":12,"message":"p may be nil"},
	{"rule":"style-nit","severity":"warning","category":"style","file":"app/svc.go","line":20,"message":"prefer fmt.Errorf"},
	{"rule":"doc-todo","severity":"info","category":"doc","file":"app/util.go","line":4,"message":"missing doc comment"}
]`

type critiqueOut struct {
	Verdict   string `json:"verdict"`
	Summary   string `json:"summary"`
	KeptCount int    `json:"kept_count"`
	Total     int    `json:"total"`
	Uncertain int    `json:"uncertain"`
	LLMUsed   bool   `json:"llm_used"`
	ElapsedMs int64  `json:"elapsed_ms"`
	Kept      []struct {
		Rule string `json:"rule"`
		File string `json:"file"`
		Line int    `json:"line"`
	} `json:"kept"`
	Dropped []struct {
		Rule            string `json:"rule"`
		CritiqueVerdict string `json:"critique_verdict"`
		CritiqueReason  string `json:"critique_reason"`
	} `json:"dropped"`
}

func decodeCritique(t *testing.T, res *mcplib.CallToolResult) critiqueOut {
	t.Helper()
	require.False(t, res.IsError, "errored: %s", toolText(res))
	var out critiqueOut
	require.NoError(t, json.Unmarshal([]byte(toolText(res)), &out))
	return out
}
