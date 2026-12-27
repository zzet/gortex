package analysis

import "github.com/zzet/gortex/internal/parser/rustparams"

func rustIsConditionConsumer(use string) bool {
	switch use {
	case "condition", "await_condition", "negated_condition", "negated_await_condition":
		return true
	}
	return false
}

// A direct bool-condition site (stamped "condition"/"await_condition"
// by the Rust extractor) requires the call's value — after .await for
// the latter — to be bool. The verdict comes only from the proposed
// shape's AST evidence: BoolEvidenceYes is compatible, BoolEvidenceNo
// is a caller mismatch at the edge's line, and Unknown (alias, generic,
// qualified lookalike) stays unresolved rather than guessed. An async
// declaration returns a Future, never bool itself, so it can never feed
// a direct condition; at an awaited site its Bool evidence is the
// awaited type, while a sync declaration is judged by AwaitedBool.
// Negated sites ("negated_*") share the same evidence table: a
// concrete std type is not Not-output-bool either, while an unknown
// type may implement Not itself and therefore stays unresolved.
func rustConditionMismatch(use string, proposed rustparams.ReturnShape) (string, bool) {
	// Awaited kinds judge by the awaited evidence; direct and negated
	// kinds fall through to the Bool evidence below.
	if use == "await_condition" || use == "negated_await_condition" {
		evidence := proposed.AwaitedBool
		if proposed.Async {
			evidence = proposed.Bool
		}
		switch evidence {
		case rustparams.BoolEvidenceYes:
			return "", true
		case rustparams.BoolEvidenceNo:
			return "awaited return type is no longer bool but is used directly as a bool condition", true
		}
		return "", false
	}
	if proposed.Async {
		return "return type is no longer bool but is used directly as a bool condition", true
	}
	switch proposed.Bool {
	case rustparams.BoolEvidenceYes:
		return "", true
	case rustparams.BoolEvidenceNo:
		return "return type is no longer bool but is used directly as a bool condition", true
	}
	return "", false
}
