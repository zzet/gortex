package mcp

import (
	"testing"
	"time"
)

// answerWithin runs fn and fails the test when it has not returned within d.
func answerWithin(t *testing.T, d time.Duration, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s waited for the running analysis pass", what)
	}
}
