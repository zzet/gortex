package query

import "github.com/zzet/gortex/internal/graph"

// UsageEvidenceClass classifies usage rows for the adaptive default. It is
// deliberately smaller than graph provenance: the adaptive decision only
// needs to know whether an eligible set has corroborated inferred-or-better
// evidence and whether a row is a known, suppressible name match.
type UsageEvidenceClass int

const (
	// UsageEvidenceUnknown covers missing provenance and unstamped legacy
	// bindings. Unknown rows are kept, sort last, and never trigger or
	// receive adaptive suppression.
	UsageEvidenceUnknown UsageEvidenceClass = iota
	// UsageEvidenceSpeculative is opt-in and outside the adaptive decision.
	UsageEvidenceSpeculative
	// UsageEvidenceNameMatch is known name-only evidence (explicit
	// text_matched, or a projected unbound candidate).
	UsageEvidenceNameMatch
	// UsageEvidenceInferred is type-heuristic corroboration (ast_inferred).
	UsageEvidenceInferred
	// UsageEvidenceConfirmed is ast_resolved or stronger (LSP).
	UsageEvidenceConfirmed
)

// ClassifyUsageEvidence classifies a displayed origin plus the wire marker
// that distinguishes an unstamped legacy binding from a known name match.
func ClassifyUsageEvidence(origin string, originUnstamped bool) UsageEvidenceClass {
	if originUnstamped {
		return UsageEvidenceUnknown
	}
	switch origin {
	case graph.OriginSpeculative:
		return UsageEvidenceSpeculative
	case graph.OriginTextMatched:
		return UsageEvidenceNameMatch
	case graph.OriginASTInferred:
		return UsageEvidenceInferred
	case graph.OriginLSPResolved, graph.OriginLSPDispatch, graph.OriginASTResolved:
		return UsageEvidenceConfirmed
	default:
		return UsageEvidenceUnknown
	}
}

// ClassifyUsageEdge classifies an edge from its current in-memory fields,
// including the raw unstamped shape before response decoration fills Origin.
func ClassifyUsageEdge(e *graph.Edge) UsageEvidenceClass {
	if e == nil {
		return UsageEvidenceUnknown
	}
	if IsSpeculativeUsageEdge(e) {
		return UsageEvidenceSpeculative
	}
	if e.IsIndeterminateUsageEvidence() {
		return UsageEvidenceUnknown
	}
	return ClassifyUsageEvidence(e.EffectiveOrigin(), false)
}

// UsageEvidenceCorroborates reports whether a class can establish
// corroborated evidence for adaptive suppression. Speculative, unknown, and
// known name-only rows do not corroborate a result.
func UsageEvidenceCorroborates(c UsageEvidenceClass) bool {
	return c == UsageEvidenceInferred || c == UsageEvidenceConfirmed
}

// UsageEvidenceSuppressibleNameMatch reports whether a class is a known
// name-only row that may be hidden when corroborated evidence exists.
func UsageEvidenceSuppressibleNameMatch(c UsageEvidenceClass) bool {
	return c == UsageEvidenceNameMatch
}

// UsageEdgesHaveCorroboratedEvidence reports whether any eligible edge is
// inferred or confirmed. Speculative, unknown, and known name-only rows do
// not corroborate a result and therefore cannot suppress known name matches.
func UsageEdgesHaveCorroboratedEvidence(edges []*graph.Edge) bool {
	for _, e := range edges {
		if UsageEvidenceCorroborates(ClassifyUsageEdge(e)) {
			return true
		}
	}
	return false
}

// IsSuppressibleUsageNameMatch reports whether e is a known name-only row
// that may be hidden when corroborated evidence exists. Unknown/indeterminate
// and speculative rows are never suppressible here.
func IsSuppressibleUsageNameMatch(e *graph.Edge) bool {
	return UsageEvidenceSuppressibleNameMatch(ClassifyUsageEdge(e))
}

// CompactUsageNameMatches removes known name matches in place and returns
// the omission counts. Callers decide whether corroborated evidence exists;
// this helper only applies the row predicate.
func CompactUsageNameMatches(edges []*graph.Edge) (kept []*graph.Edge, hidden, textHidden int) {
	kept = edges[:0]
	for _, e := range edges {
		if e == nil {
			continue
		}
		if IsSuppressibleUsageNameMatch(e) {
			hidden++
			textHidden++
			continue
		}
		kept = append(kept, e)
	}
	return kept, hidden, textHidden
}
