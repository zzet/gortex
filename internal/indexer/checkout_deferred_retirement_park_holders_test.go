//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

const retirementParkedMessage = "indexer: retirement parked a still-referenced generation"

// resetRetirementParkLog starts the process-wide park tally and repeat limit
// over for one test, and again after it.
func resetRetirementParkLog(t *testing.T) {
	t.Helper()
	reset := func() {
		retirementParkLog.mu.Lock()
		retirementParkLog.lastRepark = time.Time{}
		retirementParkLog.suppressed = 0
		retirementParkLog.totals = retirementParkTotals{}
		retirementParkLog.mu.Unlock()
	}
	reset()
	t.Cleanup(reset)
}

// The park line names what the catalog said holds the generation, logs every
// first park, logs a repeat at most once per interval with the repeats it
// skipped, and carries per-holder totals that count every park.
func TestRetirementParkLogNamesHoldersAndRateLimitsRepeats(t *testing.T) {
	resetRetirementParkLog(t)
	core, logs := observer.New(zap.InfoLevel)
	l := &CheckoutLifecycle{logger: zap.New(core)}
	routedAttached := &store_sqlite.GenerationReferencedError{GenerationID: 701, Refs: store_sqlite.ViewGenerationReferences{Routed: true, ContractAttached: true}}
	unsaid := fmt.Errorf("retire: %w", store_sqlite.ErrCatalogGenerationReferenced)
	base := time.Unix(1_800_000_000, 0)
	seq := retirementReleaseSeq()

	l.parkReferencedRetirement(701, base, seq, routedAttached)
	l.parkReferencedRetirement(702, base, seq, unsaid)
	l.parkReferencedRetirement(701, base, seq, routedAttached)                                            // first repeat: logged
	l.parkReferencedRetirement(701, base.Add(time.Second), seq, routedAttached)                           // skipped
	l.parkReferencedRetirement(702, base.Add(2*time.Second), seq, unsaid)                                 // skipped
	l.parkReferencedRetirement(701, base.Add(retirementReparkLogInterval), seq, routedAttached)           // logged, counts two skipped
	l.parkReferencedRetirement(703, base.Add(retirementReparkLogInterval+time.Second), seq, basedRefusal) // first park: always logged

	lines := logs.FilterMessage(retirementParkedMessage).All()
	require.Len(t, lines, 5)
	type want struct {
		generation int64
		holders    []any
		again      bool
		suppressed int64
		total      int64
		byHolder   map[string]any
	}
	for i, w := range []want{
		{701, []any{"routed", "contract_attached"}, false, 0, 1, map[string]any{"routed": int64(1), "contract_attached": int64(1)}},
		{702, []any{"unknown"}, false, 0, 2, map[string]any{"routed": int64(1), "contract_attached": int64(1), "unknown": int64(1)}},
		{701, []any{"routed", "contract_attached"}, true, 0, 3, map[string]any{"routed": int64(2), "contract_attached": int64(2), "unknown": int64(1)}},
		{701, []any{"routed", "contract_attached"}, true, 2, 6, map[string]any{"routed": int64(4), "contract_attached": int64(4), "unknown": int64(2)}},
		{703, []any{"based"}, false, 0, 7, map[string]any{"routed": int64(4), "contract_attached": int64(4), "unknown": int64(2), "based": int64(1)}},
	} {
		fields := lines[i].ContextMap()
		require.Equal(t, w.generation, fields["generation"], "line %d", i)
		require.Equal(t, w.holders, fields["holders"], "line %d", i)
		require.Equal(t, w.again, fields["again"], "line %d", i)
		require.Equal(t, w.suppressed, fields["suppressed"], "line %d", i)
		require.Equal(t, w.total, fields["parks_total"], "line %d", i)
		require.Equal(t, w.byHolder, fields["parks_by_holder"], "line %d", i)
		require.Contains(t, fields, "parked", "line %d", i)
	}
}

// The tally does not depend on a logger: a lifecycle without one still counts
// its parks for the next line another lifecycle logs.
func TestRetirementParkLogCountsParksWithoutLogger(t *testing.T) {
	resetRetirementParkLog(t)
	base := time.Unix(1_800_000_000, 0)
	seq := retirementReleaseSeq()
	(&CheckoutLifecycle{}).parkReferencedRetirement(801, base, seq, basedRefusal)

	core, logs := observer.New(zap.InfoLevel)
	(&CheckoutLifecycle{logger: zap.New(core)}).parkReferencedRetirement(802, base, seq, basedRefusal)
	lines := logs.FilterMessage(retirementParkedMessage).All()
	require.Len(t, lines, 1)
	require.Equal(t, int64(2), lines[0].ContextMap()["parks_total"])
	require.Equal(t, map[string]any{"based": int64(2)}, lines[0].ContextMap()["parks_by_holder"])
}
