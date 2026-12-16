package daemon

import (
	"encoding/hex"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Daemon session ids are bearer tokens: each must carry 128 bits of
// crypto/rand entropy, like the Streamable HTTP transport's ids.
func TestNewSessionIDCarries128RandomBits(t *testing.T) {
	seen := make(map[string]bool, 1000)
	for range 1000 {
		id := newSessionID()
		require.True(t, strings.HasPrefix(id, "sess_"), "id %q keeps the sess_ prefix", id)
		raw, err := hex.DecodeString(strings.TrimPrefix(id, "sess_"))
		require.NoError(t, err, "id %q is hex after the prefix", id)
		require.Len(t, raw, 16, "id %q must carry 16 random bytes", id)
		require.False(t, seen[id], "duplicate session id %q", id)
		seen[id] = true
	}
}

// Register and RegisterDetached mint their ids through newSessionID.
func TestRegisteredSessionIDsAreFullLength(t *testing.T) {
	r := NewSessionRegistry()
	detached := r.RegisterDetached("", Handshake{Mode: ModeMCP})
	require.Len(t, detached.ID, len("sess_")+32)
}
