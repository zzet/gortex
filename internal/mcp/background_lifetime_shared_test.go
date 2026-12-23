package mcp

import (
	"testing"
	"time"
)

func awaitMaintenanceDone(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("admitted maintenance owner did not actually finish")
	}
}
