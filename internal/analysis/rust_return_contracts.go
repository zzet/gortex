package analysis

import (
	"fmt"
	"strconv"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/rustparams"
)

// A usage label counts sites, not expected types. Only a constraint observed
// on this particular edge can turn a return change into a caller mismatch.
func (r *VerifyResult) checkRustReturns(g graph.Reader, node *graph.Node, old, proposed rustparams.ReturnShape) {
	if old.Value.Key == proposed.Value.Key && old.Async == proposed.Async {
		return
	}
	knownShape := old.Iterator != "" || proposed.Iterator != "" || old.Value.Tuple > 0 || proposed.Value.Tuple > 0
	checked := 0
	for _, e := range g.GetInEdges(node.ID) {
		if e.Kind != graph.EdgeCalls || e.IsSpeculative() {
			continue
		}
		use, _ := e.Meta["rust_return_consumer"].(string)
		// Edges carrying field/index/?/await projection evidence are
		// checked against the full type trees by
		// checkRustReturnProjections; without a consumer constraint of
		// its own this checker could only report them unresolved.
		if use == "" && rustProjectionEvidence(e) {
			continue
		}
		// A tuple pattern or for loop is evidence even when both return
		// types are opaque aliases. A method named map alone is not.
		if !knownShape && use != "tuple" && use != "for" && !rustIsConditionConsumer(use) {
			continue
		}
		if checked == MaxVerifiedCallers {
			r.addUnknown(fmt.Sprintf("%s: Rust return verification incomplete after %d call sites", node.ID, checked))
			return
		}
		checked++
		mismatch, resolved := rustReturnMismatch(e, use, old, proposed)
		if resolved && mismatch == "" {
			continue
		}
		var caller *graph.Node
		if resolved {
			caller = g.GetNode(e.From)
		}
		if caller == nil {
			if use == "" {
				use = graph.ReturnUsageOf(e)
				if use == "" {
					use = "unclassified"
				}
			}
			r.addUnknown(fmt.Sprintf("%s: Rust return verification incomplete: %s consumer type unresolved at %s:%d", node.ID, use, e.From, e.Line))
			continue
		}
		r.Violations = append(r.Violations, ContractViolation{
			SymbolID: caller.ID, Name: caller.Name, FilePath: caller.FilePath, Line: e.Line,
			Kind: "caller_mismatch", Description: mismatch + " in " + node.ID, RepoPrefix: caller.RepoPrefix,
		})
	}
}

func rustProjectionEvidence(e *graph.Edge) bool {
	if stamp, _ := e.Meta["rust_projection"].(string); stamp != "" {
		return true
	}
	incomplete, _ := e.Meta["rust_projection_incomplete"].(bool)
	return incomplete
}

func rustReturnMismatch(e *graph.Edge, use string, old, proposed rustparams.ReturnShape) (string, bool) {
	if rustIsConditionConsumer(use) {
		return rustConditionMismatch(use, proposed)
	}
	before, after := old.Value, proposed.Value
	context := "return"
	switch use {
	case "":
		return "", graph.ReturnUsageOf(e) == graph.ReturnUsageDiscarded
	case "tuple":
	default:
		// A for loop (like .into_iter()) needs IntoIterator. Direct
		// iterator adaptors require Iterator itself, not just a collection.
		borrowed := use == "iter" || use == "iter_mut"
		needsIterator := !borrowed && use != "for" && use != "into_iter"
		if borrowed && (old.Iterator != "Vec" && old.Iterator != "array" || old.Iterator != proposed.Iterator) {
			return "", false
		}
		if old.Iterator == "" || needsIterator && old.Iterator != "Iterator" {
			return "", false
		}
		if proposed.Iterator == "" {
			if proposed.Value.Tuple == 0 { // a named type may itself implement Iterator
				return "", false
			}
			return fmt.Sprintf("%s requires an iterable return", use), true
		}
		if needsIterator && proposed.Iterator != "Iterator" {
			return fmt.Sprintf("%s requires an Iterator return, not %s", use, proposed.Iterator), true
		}
		before, after = old.Item, proposed.Item
		if use == "count" || before.Key != "" && before.Key == after.Key {
			return "", true
		}
		context = "iterator item consumed by " + use
	}
	if arity, _ := e.Meta["rust_tuple_arity"].(string); arity != "" && arity == strconv.Itoa(before.Tuple) {
		if after.Tuple < 0 {
			return fmt.Sprintf("%s no longer matches a %d-element tuple pattern", context, before.Tuple), true
		}
		if after.Tuple > 0 && before.Tuple != after.Tuple {
			return fmt.Sprintf("%s tuple arity changed from %d to %d", context, before.Tuple, after.Tuple), true
		}
		if use == "tuple" && before.Tuple == after.Tuple && graph.ReturnUsageOf(e) == graph.ReturnUsageDiscarded && e.Meta["rust_return_expected"] == nil {
			return "", true
		}
	}
	if expected, _ := e.Meta["rust_return_expected"].(string); expected != "" && after.Key != "" {
		if after.Key == expected {
			return "", true
		}
		if before.Key == expected && after.Tuple != 0 {
			return context + " type changed from the caller's explicit annotation", true
		}
	}
	return "", false
}
