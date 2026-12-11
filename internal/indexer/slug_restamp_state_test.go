package indexer

import "testing"

func TestSlugReconcilerStateTransitions(t *testing.T) {
	var nilMI *MultiIndexer
	if got := nilMI.SlugRestampState("app"); got != "" {
		t.Fatalf("nil MultiIndexer SlugRestampState = %q, want empty", got)
	}

	var r slugReconciler
	if got := r.state("app"); got != "" {
		t.Fatalf("initial state = %q, want empty", got)
	}

	// Scheduled / running re-stamp reports "restamping".
	r.mu.Lock()
	r.running = true
	r.mu.Unlock()
	r.markPending("app", true)
	if got := r.state("app"); got != SlugRestampPending {
		t.Fatalf("running pending state = %q, want %q", got, SlugRestampPending)
	}

	// Completing the re-stamp clears the state back to empty.
	r.markPending("app", false)
	if got := r.state("app"); got != "" {
		t.Fatalf("cleared state = %q, want empty", got)
	}

	// When a re-stamp stays pending after retries stop, state is "failed".
	r.markPending("app", true)
	r.mu.Lock()
	r.running = false
	r.failed = map[string]bool{"app": true}
	r.mu.Unlock()
	if got := r.state("app"); got != SlugRestampFailed {
		t.Fatalf("exhausted state = %q, want %q", got, SlugRestampFailed)
	}

	// A new scheduled attempt clears the failed flag and returns to "restamping".
	r.mu.Lock()
	r.running = true
	r.mu.Unlock()
	r.markPending("app", true)
	if got := r.state("app"); got != SlugRestampPending {
		t.Fatalf("retried state = %q, want %q", got, SlugRestampPending)
	}
}
