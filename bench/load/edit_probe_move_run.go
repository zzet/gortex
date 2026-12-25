package main

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
)

func (r *editProbeRuntime) movePaths() map[string]editProbeMovePath {
	out := make(map[string]editProbeMovePath, 2)
	for role, path := range map[string]string{"source": r.plan.File, "target": r.p.Repos[0].Corpus.EditDestination} {
		out[role] = editProbeMovePath{Relative: path, Qualified: r.p.Repos[0].Prefix + "/" + path, Absolute: filepath.Join(r.p.Repos[0].Path, filepath.FromSlash(path))}
	}
	return out
}

func movePublicFactsComplete(record editProbeRecord) bool {
	if len(record.Readbacks) != 4 || len(record.FirstCorrect) != 8 {
		return false
	}
	readbacks := map[string]bool{"file": false, "source": false, "old_source_absent": false, "source_file_after_move": false}
	for _, readback := range record.Readbacks {
		seen, known := readbacks[readback.Kind]
		if !known || seen || !readback.Correct {
			return false
		}
		readbacks[readback.Kind] = true
	}
	return moveProbesComplete(record)
}

func moveProbesComplete(record editProbeRecord) bool {
	if len(record.FirstCorrect) != 8 {
		return false
	}
	for _, name := range []string{"source", "summary", "editing_context", "search_visible", "text", "callers", "call_chain", "old_source_absent"} {
		first, present := record.FirstCorrect[name]
		if !present || first.Value == nil {
			return false
		}
	}
	return true
}

// Only the original, exactly identified per-file owner can freeze a terminal
// refusal. Missing/foreign rows and late pending callbacks remain collecting.
func moveOwnedRefusal(row map[string]any, refs editProbeMoveReferences, file editProbeMoveFileReference) bool {
	child, _ := row["physical_commit"].(map[string]any)
	availability, _ := child["shared_owner_accounting_v1_availability"].(map[string]any)
	if availability["state"] == "pending" {
		return false // graph completion does not freeze the actual owner's C1 yet
	}
	direct, _ := row["direct_reconcile_state"].(string)
	repair, _ := row["read_assisted_reconcile_state"].(string)
	immutable := direct == "observed" || repair == "observed" || strings.HasPrefix(direct, "unavailable_") && strings.HasPrefix(repair, "unavailable_")
	return row["found"] == true && row["receipt_kind"] == "move_file_observation" && row["receipt"] == file.Receipt && row["operation_id"] == refs.OperationID && row["source_id"] == refs.SourceID && row["target_id"] == refs.TargetID && row["path"] == file.Path && row["role"] == file.Role && immutable
}

const queuedMoveGraphBasis = "original_move_files_terminal_physical_commits"

// A queued move can prove graph completion without timing a publication.
// Only trust the physical commits embedded in both original observations.
// Any shared-owner fields go through accountingForMoveStatuses instead.
func (r *editProbeRuntime) queuedMoveGraph(statuses map[string]map[string]any, accounting editProbeMoveAccounting, checkoutID string) (terminal, pending bool) {
	if accounting.State != "qualified_queued_ack_write_only" || len(accounting.Files) != 2 || r.p == nil || len(r.p.Repos) == 0 {
		return false, false
	}
	paths := r.movePaths()
	var receipt, incarnation string
	var sequence uint64
	for _, file := range accounting.Files {
		row := statuses[file.Role]
		child, _ := row["physical_commit"].(map[string]any)
		id, _ := child["receipt"].(string)
		seq, err := strconvEditProbeUint(child["commit_seq"])
		path, _ := child["path"].(string)
		if editProbeSharedReplyError(row) != nil || editProbeSharedReplyError(child) != nil ||
			editProbeHasSharedOwnerFields(row) || !movePhysicalChildBound(row, child, file.Blob) {
			return false, false
		}
		// Receipt IDs are allocated before the write, disk sequences on commit.
		if child["found"] != true || child["tool"] != "move_symbol" || child["disk_status"] != "committed" ||
			!movePositiveSuffix(id, "commit-") || id == receipt || err != nil || seq == 0 || seq == sequence ||
			!movePathMatches(path, paths[file.Role]) || child["receipt_kind"] != nil {
			return false, false
		}
		if retry, ok := child["retry_safe"]; ok && retry != false {
			return false, false
		}
		if mutation := child["mutation_id"]; mutation != nil && mutation != "" {
			return false, false
		}
		// The daemon binds each child to its original observation. The record
		// pins the checkout ID, and both writes must share one incarnation.
		scope, generation := child["checkout_id"], child["checkout_incarnation"]
		if checkoutID == "" {
			if scope != nil && scope != "" || generation != nil && generation != "" {
				return false, false
			}
		} else {
			current, _ := generation.(string)
			if scope != checkoutID || strings.TrimSpace(current) == "" || incarnation != "" && current != incarnation {
				return false, false
			}
			incarnation = current
		}
		receipt, sequence = id, seq
		// The daemon seeds an in-flight child as stale before recording an outcome.
		graph := child["graph_status"]
		if (graph == "pending" || graph == "stale") && child["graph_status_terminal"] == false {
			pending = true
		} else if graph != "fresh" || child["graph_status_terminal"] != true {
			return false, false
		}
	}
	return !pending, pending
}

// Own-ACK readbacks precede these separate observation queries. Shared A is
// validated once across the two original files; no physical P/B fallback exists.
func (r *editProbeRuntime) collectMoveEvidence(ctx context.Context, s *editProbeState, refs editProbeMoveReferences, wireID int64) {
	for ctx.Err() == nil {
		statuses := make(map[string]map[string]any, 2)
		refused := false
		if refs.validateReferences() == nil {
			for i, file := range refs.Files {
				req := request{Tool: "change", Operation: "receipt", Arguments: map[string]any{"operation": "receipt", "options": map[string]any{"receipt": file.Receipt}}}
				raw, _, err := r.perform(ctx, s, s.client, req, "move_file_status:"+file.Role, "probe", 200+i)
				if errors.Is(err, errEditProbeEvidenceIncomplete) {
					return
				}
				if err == nil {
					row, decodeErr := decodeEditProbeResult(raw)
					if decodeErr == nil {
						statuses[file.Role] = row
						refused = refused || moveOwnedRefusal(row, refs, file)
					}
				}
			}
		}
		accounting := r.accountingForMoveStatuses(ctx, statuses, refs, wireID)
		s.mu.Lock()
		queuedTerminal, queuedPending := r.queuedMoveGraph(statuses, accounting, s.record.CheckoutID)
		s.record.MoveAccounting = &accounting
		all := movePublicFactsComplete(s.record)
		// Only the current pair of receipts can excuse unavailable timing.
		if s.record.GraphTerminalBasis == queuedMoveGraphBasis {
			s.record.GraphTerminal = false
			s.record.GraphTerminalBasis = ""
		}
		if editProbeMoveAccountingComplete(accounting) || queuedTerminal {
			s.record.GraphTerminal = true
			r.settlePendingLocked(s)
			s.record.GraphTerminalBasis = "original_move_files_actual_accepted_reconcile"
			if queuedTerminal {
				s.record.GraphTerminalBasis = queuedMoveGraphBasis
			} else if accounting.State == "observed_move_shared_owner_windows_checks_pass" {
				s.record.GraphTerminalBasis = "original_move_files_actual_shared_execution"
			}
		} else if !r.requireAccounting && all {
			// Old controls may have no instrumentation. Public facts establish only
			// functional completion, never an observed graph receipt or zero phases.
			s.record.GraphTerminalBasis = "baseline_complete_public_move_facts_no_receipt_proof"
		}
		// A queued direct-window refusal does not settle a pending physical child.
		done := moveProbesComplete(s.record) && (!r.requireAccounting || editProbeMoveAccountingComplete(accounting) || refused && !queuedPending || refs.ReferenceError != "")
		s.mu.Unlock()
		if done {
			return
		}
		if waitContext(ctx, editProbePeriod) != nil {
			return
		}
	}
}

func editProbeMoveAccountingComplete(accounting editProbeMoveAccounting) bool {
	return accounting.State == "observed_move_windows_checks_pass" || accounting.State == "observed_move_shared_owner_windows_checks_pass"
}

// Keep missing publication windows visible in MoveAccounting.Reasons.
// Only the exact terminal child pair can excuse those missing measurements.
func moveAccountingSufficient(record *editProbeRecord) bool {
	a := record.MoveAccounting
	if a == nil {
		return false
	}
	return editProbeMoveAccountingComplete(*a) || a.State == "qualified_queued_ack_write_only" && record.GraphTerminal && record.GraphTerminalBasis == queuedMoveGraphBasis
}
