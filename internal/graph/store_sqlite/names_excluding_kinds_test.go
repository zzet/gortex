package store_sqlite

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// The id step of FindNodesByNamesExcludingKinds must not read table rows:
// that is the whole saving over a filtered single SELECT on a WITHOUT ROWID
// table.
func TestNamesExcludingKindsIDQueryIsACoveringIndexSearch(t *testing.T) {
	s := openPayloadStore(t)
	plan := planOf(t, s, namesExcludingKindsIDQuery(2, 2), "a", "b", 0, "local", "param")
	require.Contains(t, plan, "COVERING INDEX nodes_by_name", plan)
}
