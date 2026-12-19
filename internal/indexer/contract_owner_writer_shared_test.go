package indexer

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/contracts"
)

// Serialize the full record, including metadata and ownership, and count
// multiplicity. An ID-keyed map would hide the exact regression under test.
func bridgeRoundtripRecordMultiset(t *testing.T, records []contracts.Contract) map[string]int {
	t.Helper()
	set := make(map[string]int, len(records))
	for _, c := range records {
		encoded, err := json.Marshal(c)
		require.NoError(t, err)
		set[string(encoded)]++
	}
	return set
}
