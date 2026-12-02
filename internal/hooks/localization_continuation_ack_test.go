package hooks

import (
	"testing"

	"github.com/zzet/gortex/internal/localizationauth"
)

func TestLocalizationContinuationAcknowledgementRetiresOnlyItsTurnMarker(t *testing.T) {
	configureLocalizationTerminalTestHome(t)
	identity := beginTestLocalizationTurn(t, "continuing", "original-prompt", t.TempDir())
	tool := gortexMCPToolPrefix + "explore"
	delayed := captureTerminalAuthToken(t, identity, tool, "delayed-terminal", map[string]any{"operation": "localize"})
	publishTestTerminalReceipt(t, delayed, true)
	if !markLocalizationTerminal(identity, localizationTerminalContractV2) {
		t.Fatal("terminal marker was not recorded")
	}
	arguments := map[string]any{
		"operation": "task", "task": "Change the storage index",
		"options": map[string]any{"continue_task": true},
	}
	captureTerminalAuthToken(t, identity, tool, "failed-continuation", arguments)
	failed := localizationPostToolPayload(t, tool, "failed-continuation", identity, strippedToolResponse())
	if _, observed := observeLocalizationTerminal(failed); observed || !hasLocalizationTerminal(identity) {
		t.Fatal("a response without an authenticated acknowledgement must retain the marker")
	}

	token := captureTerminalAuthToken(t, identity, tool, "accepted-continuation", arguments)
	if !localizationauth.Publish(token, localizationauth.Receipt{
		Continued: true, ContractVersion: localizationTerminalContractV2,
	}) {
		t.Fatal("could not write continuation acknowledgement for the real hook token")
	}
	accepted := localizationPostToolPayload(t, tool, "accepted-continuation", identity, strippedToolResponse())
	if _, observed := observeLocalizationTerminal(accepted); observed || hasLocalizationTerminal(identity) {
		t.Fatal("the authenticated continuation must release the current marker without emitting another terminal instruction")
	}
	late := localizationPostToolPayload(t, tool, "delayed-terminal", identity, strippedToolResponse())
	if _, observed := observeLocalizationTerminal(late); observed || hasLocalizationTerminal(identity) {
		t.Fatal("a delayed terminal receipt must not rearm the retired turn")
	}
	next := beginTestLocalizationTurn(t, identity.SessionID, "next-prompt", identity.CWD)
	if !markLocalizationTerminal(next, localizationTerminalContractV2) || !hasLocalizationTerminal(next) {
		t.Fatal("the continuation affected the next user prompt")
	}
}
