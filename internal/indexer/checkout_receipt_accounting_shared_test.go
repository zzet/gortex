package indexer

import "testing"

// requireCheckoutBackgroundRefusal checks a record's B is the frozen refusal
// of a checkout ticket, in that ticket's domain, under the record's current key.
func requireCheckoutBackgroundRefusal(t *testing.T, label string, record *PublicationPhaseRecord, ticket uint64, accepted string) {
	t.Helper()
	winner, refusal := record.CoalescedPublicationEvidence()
	want := RequestedBackgroundUnavailable{
		PublicationKey: record.Key(), Scope: "requested_background_observation", Reason: "serving_attempt_binding_mismatch",
		RequestedGeneration: ticket, LastObservedGeneration: ticket, ObservedNativeHandoffs: 0,
		BindingPredicate: "checkout_refresh_cycle", BackgroundStage: "returned", AcceptedAttemptStage: accepted,
	}
	if winner != nil || refusal == nil || *refusal != want {
		t.Fatalf("%s: B = %+v (winner %+v), want %+v", label, refusal, winner, want)
	}
	if background := record.RequestedBackground(); background != nil {
		t.Fatalf("%s: a checkout ticket has no measured B window: %+v", label, background)
	}
}
