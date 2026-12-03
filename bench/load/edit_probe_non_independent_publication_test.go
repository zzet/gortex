package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/bench/receiptproof"
)

func TestEditProbeQualifiesTypedNonIndependentPublication(t *testing.T) {
	for _, mode := range []string{
		"typed_owned", "untyped_later_generation", "wrong_reason", "malformed_reason", "foreign_requested", "foreign_applied",
		"nonincreasing_proof", "uncommitted_status", "nonterminal_status", "pending_tier", "unsafe_first_read", "claimed_stale",
		"independent_winner", "physical_phase",
	} {
		t.Run(mode, func(t *testing.T) {
			record, status := functionalUnavailableRecordFixture(t, true)
			status["disk_status"] = "committed"
			status["applied_generation"] = json.Number("4")
			proof := map[string]any{
				"reason": "non_independent_publication", "requested_generation": json.Number("3"),
				"applied_generation": json.Number("4"),
			}
			status["coalesced_publication_unavailable"] = proof
			switch mode {
			case "untyped_later_generation":
				delete(status, "coalesced_publication_unavailable")
			case "wrong_reason":
				proof["reason"] = "preexisting_path_work"
			case "malformed_reason":
				proof["reason"] = true
			case "foreign_requested":
				proof["requested_generation"] = json.Number("2")
			case "foreign_applied":
				proof["applied_generation"] = json.Number("5")
			case "nonincreasing_proof":
				proof["applied_generation"] = proof["requested_generation"]
			case "uncommitted_status":
				status["disk_status"] = "pending"
			case "nonterminal_status":
				status["graph_status_terminal"] = false
			case "pending_tier":
				status["tier_state"].(map[string]any)["relations"] = "pending"
			case "unsafe_first_read":
				record.Readbacks[0].Correct = false
			case "claimed_stale":
				record.StaleClaimedFresh = true
			case "independent_winner":
				status["coalesced_publication"] = map[string]any{}
			case "physical_phase":
				status["phases_ms"].(map[string]any)["apply"] = json.Number("0")
			}

			raw, err := json.Marshal(stubContent(status))
			require.NoError(t, err)
			decoded, err := decodeEditProbeResult(raw)
			require.NoError(t, err)
			record.Accounting = checkEditProbeAccounting(decoded, record.Receipt)
			onlyAccountingShortfall(&record)
			record.PhasesMS, record.MutationTiers = editProbePhases(decoded, "status exposes no phases_ms"), editProbeStatusTiers(decoded)
			record.functionalUnavailableStatus = functionalUnavailableStatus(decoded, raw, 41, record.Accounting)
			scope := &editProbePhysicalWriteScope{Kind: "shared_worktree_file", File: "sample.go", Editors: 4}
			qualified := classifyFunctionalUnavailableRecord(&record, scope)
			require.Equal(t, mode == "typed_owned", qualified, "strict accounting: %+v", record.Accounting)
			if !qualified {
				require.Nil(t, record.FunctionalUnavailable)
				return
			}
			require.Equal(t, receiptproof.FunctionalUnavailableOutcome, record.Outcome)
			require.NotNil(t, record.FunctionalUnavailable)
			require.Equal(t, "unavailable", record.Accounting.State)
			require.Nil(t, record.Accounting.P)
			require.Nil(t, record.Accounting.B)
			require.Nil(t, record.CoalescedFunctional)
			require.Nil(t, record.Superseded)
			require.Contains(t, record.FunctionalUnavailable.AccountingError, "preexisting_path_work")
			require.Equal(t, uint64(3), record.FunctionalUnavailable.Status.Requested)
			require.Equal(t, uint64(4), record.FunctionalUnavailable.Status.Applied)
			require.EqualValues(t, 41, record.FunctionalUnavailable.Status.WireID)
			require.Equal(t, fmt.Sprintf("%x", sha256.Sum256(raw)), record.FunctionalUnavailable.Status.SHA256)
		})
	}
}
