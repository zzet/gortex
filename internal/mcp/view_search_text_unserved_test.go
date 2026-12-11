package mcp

import "testing"

// The refusal an unserved checkout search gives keeps the reason clients
// match on, and a more specific reason rides after it.
func TestCheckoutTextUnservedReasonKeepsTheMatchedPrefix(t *testing.T) {
	if got := checkoutTextUnservedReason(""); got != "nothing indexes its working copy for text search" {
		t.Fatalf("the plain refusal changed: %q", got)
	}
	got := checkoutTextUnservedReason("its coordinator did not start")
	if want := "nothing indexes its working copy for text search: its coordinator did not start"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
