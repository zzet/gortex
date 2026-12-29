package analysis

import "github.com/zzet/gortex/internal/parser/rustparams"

func rustIsConditionConsumer(use string) bool {
	switch use {
	case "condition", "await_condition", "negated_condition", "negated_await_condition":
		return true
	}
	return false
}

// Direct conditions consume the declared value. Awaiting an async fn
// yields that value too; awaiting a sync fn requires a proven Future.
func rustConditionMismatch(use string, proposed rustparams.ReturnShape) (string, bool) {
	awaited := use == "await_condition" || use == "negated_await_condition"
	direct, negated := proposed.Bool, proposed.NegatedBool
	if awaited && !proposed.Async {
		direct, negated = proposed.AwaitedBool, proposed.AwaitedNegatedBool
	} else if !awaited && proposed.Async {
		direct, negated = rustparams.BoolEvidenceNo, rustparams.BoolEvidenceNo
	}
	evidence := direct
	if use == "negated_condition" || use == "negated_await_condition" {
		evidence = negated
	}
	switch evidence {
	case rustparams.BoolEvidenceYes:
		return "", true
	case rustparams.BoolEvidenceNo:
		if awaited {
			return "awaited return type is no longer bool but is used directly as a bool condition", true
		}
		return "return type is no longer bool but is used directly as a bool condition", true
	}
	return "", false
}
