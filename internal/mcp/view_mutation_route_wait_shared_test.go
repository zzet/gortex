package mcp

import (
	"testing"
	"time"
)

func shortenMutationRouteWait(t *testing.T, poll time.Duration) {
	t.Helper()
	previous := mutationRouteWaitPoll
	mutationRouteWaitPoll = poll
	t.Cleanup(func() { mutationRouteWaitPoll = previous })
}
