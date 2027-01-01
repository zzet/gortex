package store_sqlite

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// smallRetirableGenerations are n failed generations of one node and one edge.
func smallRetirableGenerations(t *testing.T, s *Store, n int) []int64 {
	t.Helper()
	ids := make([]int64, 0, n)
	for i := range n {
		request := payloadRequest()
		request.LayerID, request.ConfigHash = fmt.Sprintf("small-%d", i), fmt.Sprintf("small-%d", i)
		id, handle, err := s.BeginPayloadGeneration(t.Context(), request)
		require.NoError(t, err)
		require.NoError(t, handle.AddBatchChecked(
			[]*graph.Node{{ID: "small/a.go::A", Kind: graph.KindFunction, Name: "A", FilePath: "small/a.go"}},
			[]*graph.Edge{{From: "small/a.go::A", To: "small/a.go::A", Kind: graph.EdgeCalls, FilePath: "small/a.go", Line: 1}}))
		require.NoError(t, s.Catalog().SetViewGenerationState(t.Context(), id, ViewGenerationFailed, ViewGenerationBuilding))
		ids = append(ids, id)
	}
	return ids
}

func generationGraphRows(t *testing.T, s *Store, id int64) (rows int) {
	t.Helper()
	require.NoError(t, s.db.QueryRow(`SELECT (SELECT COUNT(*) FROM nodes WHERE view_gen = ?1) + (SELECT COUNT(*) FROM edges WHERE view_gen = ?1)`, id).Scan(&rows))
	return rows
}

// frozenQuantumClock keeps a wide quantum's budget unspent, or spends it at
// the clock's nth reading.
func frozenQuantumClock(ctx context.Context, spentAfter int) context.Context {
	now, readings := time.Now(), 0
	return context.WithValue(ctx, payloadQuantumClockKey{}, func() time.Time {
		readings++
		if spentAfter > 0 && readings > spentAfter {
			return now.Add(payloadWideQuantumBudget)
		}
		return now
	})
}

func TestWideQuantumRetiresCompanionsInItsTransaction(t *testing.T) {
	s, _ := quantumPayloadFixture(t)
	ids := smallRetirableGenerations(t, s, 5)
	leased := ids[3]
	inUse := func(id int64) bool { return id == leased }
	ctx := WithRetirementCompanions(WithWideRetirementQuantum(frozenQuantumClock(t.Context(), 0)), ids, inUse)
	observed := map[int64]int64{}
	s.OnGenerationRetired(func(retired RetiredGeneration) {
		// A save must not have to wait for what the observer does.
		wait, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := s.writeMu.LockContext(wait); err != nil {
			t.Errorf("generation %d is reported while the writer lock is held: %v", retired.Generation.GenerationID, err)
		} else {
			s.writeMu.Unlock()
		}
		observed[retired.Generation.GenerationID] = retired.Rows
	})

	progress, err := s.RetirePayloadGenerationQuantum(ctx, ids[0], inUse)
	require.NoError(t, err)
	require.True(t, progress.CatalogRemoved)
	require.EqualValues(t, 1, progress.ChunksCommitted, "one transaction serves them all")
	require.Equal(t, []RetiredCompanion{{GenerationID: ids[1]}, {GenerationID: ids[2]}, {GenerationID: ids[4]}}, progress.Companions)
	require.Len(t, observed, 4)
	for _, companion := range progress.Companions {
		require.GreaterOrEqual(t, observed[companion.GenerationID], int64(2), "its node and its edge")
	}
	s.OnGenerationRetired(nil)
	for _, id := range ids {
		state, found := generationState(t, s, id)
		if id == leased {
			require.True(t, found)
			require.Equal(t, ViewGenerationFailed, state, "a companion in use is not even fenced")
			require.Equal(t, 2, generationGraphRows(t, s, id))
			continue
		}
		require.False(t, found)
		require.Zero(t, generationGraphRows(t, s, id))
	}

	// A narrow quantum, the one that runs between saves, takes no companions.
	more := smallRetirableGenerations(t, s, 2)
	progress, _ = s.RetirePayloadGenerationQuantum(WithRetirementCompanions(t.Context(), more, nil), more[0], nil)
	require.Empty(t, progress.Companions)
	state, _ := generationState(t, s, more[1])
	require.Equal(t, ViewGenerationFailed, state)
}

// A quantum whose budget runs out between generations keeps what it finished,
// and a later quantum completes the rest.
func TestWideQuantumCompanionsStopAtItsBudget(t *testing.T) {
	s, _ := quantumPayloadFixture(t)
	ids := smallRetirableGenerations(t, s, 8)
	probe := 0
	ctx := context.WithValue(WithWideRetirementQuantum(t.Context()), payloadQuantumClockKey{}, func() time.Time { probe++; return time.Unix(0, 0) })
	_, err := s.RetirePayloadGenerationQuantum(WithRetirementCompanions(ctx, ids[1:2], nil), ids[0], nil)
	require.NoError(t, err)

	rest := ids[2:]
	ctx = WithRetirementCompanions(WithWideRetirementQuantum(frozenQuantumClock(t.Context(), probe)), rest, nil)
	progress, err := s.RetirePayloadGenerationQuantum(ctx, rest[0], nil)
	require.NoError(t, err)
	require.True(t, progress.CatalogRemoved)
	require.NotEmpty(t, progress.Companions)
	require.Less(t, len(progress.Companions), len(rest)-1, "the budget must end the transaction")

	for _, id := range rest {
		if _, found := generationState(t, s, id); !found {
			continue
		}
		for attempt := 0; attempt < 512; attempt++ {
			if progress, _ := s.RetirePayloadGenerationQuantum(t.Context(), id, nil); progress.CatalogRemoved {
				break
			}
		}
		_, found := generationState(t, s, id)
		require.False(t, found)
		require.Zero(t, generationGraphRows(t, s, id))
	}
}

// A referenced companion keeps its rows and its catalog row.
func TestWideQuantumLeavesAReferencedCompanion(t *testing.T) {
	s, published := quantumPayloadFixture(t)
	ids := smallRetirableGenerations(t, s, 1)
	request := payloadRequest()
	request.LayerID, request.ConfigHash, request.BaseGenerationID = "child", "child", published
	_, _, err := s.BeginPayloadGeneration(t.Context(), request)
	require.NoError(t, err)
	before := generationGraphRows(t, s, published)
	require.Positive(t, before)
	ctx := WithRetirementCompanions(WithWideRetirementQuantum(frozenQuantumClock(t.Context(), 0)), []int64{published}, nil)
	progress, err := s.RetirePayloadGenerationQuantum(ctx, ids[0], nil)
	require.NoError(t, err)
	require.True(t, progress.CatalogRemoved)
	require.Empty(t, progress.Companions)
	require.Equal(t, before, generationGraphRows(t, s, published))
}
