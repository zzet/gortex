package agent

import (
	"context"
	"sort"
	"testing"

	"github.com/zzet/gortex/internal/llm"
)

type recordingProvider struct{ tools []llm.ToolSpec }

func (p *recordingProvider) Name() string { return "recording" }
func (p *recordingProvider) Close() error { return nil }
func (p *recordingProvider) Complete(_ context.Context, req llm.CompletionRequest) (llm.CompletionResponse, error) {
	p.tools = req.Tools
	return llm.CompletionResponse{Text: `{"tool":"final_answer","args":{"text":"done"}}`}, nil
}

func TestRun_ToolCallSchemaDeclaresToolArgs(t *testing.T) {
	p := &recordingProvider{}
	ag, err := New(p, GortexChainTools(nil, llm.Scope{}))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := ag.Run(context.Background(), "", "who calls Foo?", 2); err != nil {
		t.Fatal(err)
	}
	schema := llm.JSONSchemaFor(llm.ShapeToolCall, p.tools)
	args := schema["properties"].(map[string]any)["args"].(map[string]any)
	props, ok := args["properties"].(map[string]any)
	if !ok {
		t.Fatalf("args declares no properties: %v", args)
	}
	got := make([]string, 0, len(props))
	for k := range props {
		got = append(got, k)
	}
	sort.Strings(got)
	want := []string{"id", "method", "path", "query", "role", "text", "type"}
	if len(got) != len(want) {
		t.Fatalf("args properties=%v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("args properties=%v want %v", got, want)
		}
	}
}
