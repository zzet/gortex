package indexer

import (
	"testing"
	"time"
)

func controlledAttemptWindow(t *testing.T) (*PublicationStamps, time.Time, canonicalAttemptWindow) {
	t.Helper()
	s, origin, _ := completeControlledAttempt(t)
	s.mu.Lock()
	evidence := s.freezeAttemptEvidence(origin)
	s.mu.Unlock()
	return s, origin, canonicalAttemptWindow{startNS: 1e6, endNS: 31e6, ticket: 1, accounting: evidence}
}
