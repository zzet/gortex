package mcp

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Channel ordering alone need not advance a coarse monotonic clock. Keep the
// actual handler held until a real reading is later than the frozen reply, so
// the strict late/outside-window assertions have measured separation.
func waitPastAcknowledgementReply(t *testing.T, record *editAcknowledgement) {
	t.Helper()
	record.mu.Lock()
	reply := record.reply
	record.mu.Unlock()
	require.False(t, reply.IsZero(), "caller reply must already be frozen")
	require.Eventually(t, func() bool { return time.Now().After(reply) }, 5*time.Second, time.Millisecond,
		"monotonic clock did not advance past the frozen caller reply")
}
