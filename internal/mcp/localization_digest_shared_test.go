package mcp

import (
	"encoding/json"
	"strings"
	"testing"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
)

func testEvidenceDigest() *localizationEvidenceDigest {
	return newLocalizationEvidenceDigest(localizationExploreEnvelope{
		Files:   []string{"repo/storage/disk.go", "repo/storage/cloud.go"},
		Symbols: []string{"repo/storage/disk.go::DiskStorage.Load", "repo/storage/cloud.go::CloudStorage.Load"},
		Evidence: []localizationEvidence{
			{Rank: 1, ID: "repo/storage/disk.go::DiskStorage.Load", Name: "Load", File: "repo/storage/disk.go", Line: 42, Signature: "func (s *DiskStorage) Load(key string) ([]byte, error)"},
			{Rank: 2, ID: "repo/storage/cloud.go::CloudStorage.Load", Name: "Load", File: "repo/storage/cloud.go", Line: 17},
		},
	})
}

func requireLocalizationTerminalReplay(t *testing.T, result *mcpgo.CallToolResult, _, _ string) localizationTerminalContract {
	t.Helper()
	return requireLocalizationReplayClosing(t, result, localizationAnswerReadyDirective, []string{
		"Localization for this task is complete",
		"location-only request",
		"answer from this evidence and stop",
		"options:{continue_task:true}",
	})
}

// A localization that spent its recovery allowances without corroborating
// anything replays the same structure under the closing line that says so.
func requireLocalizationUnconfirmedReplay(t *testing.T, result *mcpgo.CallToolResult) localizationTerminalContract {
	t.Helper()
	return requireLocalizationReplayClosing(t, result, localizationUnconfirmedAnswerDirective, []string{
		"The bounded lookup ended without corroboration",
		"say the match is unconfirmed",
		"options:{continue_task:true}",
	})
}

func requireLocalizationReplayClosing(
	t *testing.T, result *mcpgo.CallToolResult, directive string, required []string,
) localizationTerminalContract {
	t.Helper()
	if result == nil || result.IsError {
		t.Fatalf("terminal replay = %#v, want successful MCP result", result)
	}
	text, ok := singleTextContent(result)
	if !ok || !strings.Contains(text, directive) {
		t.Fatalf("terminal replay content = %#v", result.Content)
	}
	for _, required := range required {
		if !strings.Contains(text, required) {
			t.Fatalf("terminal replay text %q does not contain %q", text, required)
		}
	}
	structured, ok := result.StructuredContent.(map[string]any)
	if !ok {
		t.Fatalf("terminal replay structured content = %#v", result.StructuredContent)
	}
	encoded, err := json.Marshal(structured)
	if err != nil {
		t.Fatalf("marshal terminal replay: %v", err)
	}
	var contract localizationTerminalContract
	if err := json.Unmarshal(encoded, &contract); err != nil {
		t.Fatalf("decode terminal replay contract: %v", err)
	}
	if !contract.Terminal || contract.Completion.State != localizationStateAnswerReady ||
		contract.Completion.ContractVersion != localizationTerminalContractV2 ||
		contract.Completion.AllowedToolCalls != 0 || contract.Completion.FinalResponse == "" {
		t.Fatalf("terminal replay contract = %#v", contract)
	}
	// The answer rides the completion once; the top level carries only the
	// pointer to it, so the same block is never billed twice on the wire.
	if _, duplicated := structured["final_response"]; duplicated ||
		structured["directive"] != directive ||
		contract.Completion.FinalResponse == "" {
		t.Fatalf("terminal replay stable keys = %#v", structured)
	}
	if text != contract.Completion.FinalResponse {
		t.Fatalf("terminal replay text diverged from final_response: %q", text)
	}
	if !strings.HasSuffix(contract.Completion.FinalResponse, directive) {
		t.Fatalf("terminal convergence directive is outside final_response: %q", contract.Completion.FinalResponse)
	}
	return contract
}
