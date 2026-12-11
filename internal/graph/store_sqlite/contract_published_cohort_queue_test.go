package store_sqlite

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func queuedCohort(key string, at int64, fingerprint string) StoredContractCohort {
	return StoredContractCohort{
		CohortKey:   key,
		PublishedAt: at,
		Witnesses:   []graph.ContractInputWitness{{GenerationID: 3, Found: true, State: graph.ContractInputState{RepoPrefix: "repo", InputVersion: "v1", InputFingerprint: fingerprint, Accepted: true}}},
		Targets:     []StoredContractCohortTarget{{Key: graph.ContractAttachmentKey{RepoPrefix: "repo", InputVersion: "v1", InputFingerprint: fingerprint}, PayloadGeneration: 11}},
	}
}

func TestContractCohortQueueWritesTheLatestPublication(t *testing.T) {
	s := openCatalogStore(t)
	key := graph.ContractCohortPersistKey("", []string{"repo"})
	s.QueueContractPublishedCohort(queuedCohort(key, 1, "one"))
	s.QueueContractPublishedCohort(queuedCohort(key, 2, "two"))
	require.NoError(t, s.FlushContractPublishedCohorts(t.Context()))
	loaded, err := s.LatestContractPublishedCohortContext(t.Context(), key)
	require.NoError(t, err)
	require.NotNil(t, loaded)
	require.Equal(t, "two", loaded.Witnesses[0].State.InputFingerprint)
}

// A queued prune is a compare-and-delete of the row the reader loaded: it never
// removes a newer publication, whether that is already stored or still queued.
func TestContractCohortQueuePruneNeverRemovesANewerRow(t *testing.T) {
	s := openCatalogStore(t)
	key := graph.ContractCohortPersistKey("", []string{"repo"})
	require.NoError(t, s.SaveContractPublishedCohortContext(t.Context(), queuedCohort(key, 1, "old")))
	old, err := s.LatestContractPublishedCohortContext(t.Context(), key)
	require.NoError(t, err)

	require.NoError(t, s.SaveContractPublishedCohortContext(t.Context(), queuedCohort(key, 2, "stored")))
	s.QueueContractPublishedCohortPrune(old)
	require.NoError(t, s.FlushContractPublishedCohorts(t.Context()))
	survived, err := s.LatestContractPublishedCohortContext(t.Context(), key)
	require.NoError(t, err)
	require.Equal(t, "stored", survived.Witnesses[0].State.InputFingerprint)

	s.QueueContractPublishedCohort(queuedCohort(key, 3, "queued"))
	s.QueueContractPublishedCohortPrune(survived)
	require.NoError(t, s.FlushContractPublishedCohorts(t.Context()))
	latest, err := s.LatestContractPublishedCohortContext(t.Context(), key)
	require.NoError(t, err)
	require.Equal(t, "queued", latest.Witnesses[0].State.InputFingerprint)

	s.QueueContractPublishedCohortPrune(latest)
	require.NoError(t, s.FlushContractPublishedCohorts(t.Context()))
	gone, err := s.LatestContractPublishedCohortContext(t.Context(), key)
	require.NoError(t, err)
	require.Nil(t, gone, "an unchanged unusable row is pruned")
}

func TestContractCohortTableIsCapped(t *testing.T) {
	s := openCatalogStore(t)
	for i := range 5 {
		require.NoError(t, s.SaveContractPublishedCohortContext(t.Context(), queuedCohort(fmt.Sprintf("key-%d", i), int64(i), "f")))
	}
	require.NoError(t, s.trimContractPublishedCohorts(t.Context(), 3))
	for i := range 5 {
		row, err := s.LatestContractPublishedCohortContext(t.Context(), fmt.Sprintf("key-%d", i))
		require.NoError(t, err)
		require.Equal(t, i >= 2, row != nil, "key-%d kept=%v, want the newest three", i, row != nil)
	}
}

// A cohort published just before shutdown is written by Close, so the next
// process can serve it.
func TestContractCohortQueueFlushesAtClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cohorts.sqlite")
	s, err := Open(path)
	require.NoError(t, err)
	key := graph.ContractCohortPersistKey("", []string{"repo"})
	s.QueueContractPublishedCohort(queuedCohort(key, 1, "at-close"))
	require.NoError(t, s.Close())

	reopened, err := Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	row, err := reopened.LatestContractPublishedCohortContext(t.Context(), key)
	require.NoError(t, err)
	require.NotNil(t, row)
	require.Equal(t, "at-close", row.Witnesses[0].State.InputFingerprint)
}

func TestContractCohortQueueCloseCancelsBlockedWriter(t *testing.T) {
	s := openCatalogStore(t)
	release, err := s.HoldWriteGate(t.Context())
	require.NoError(t, err)
	defer release()

	key := graph.ContractCohortPersistKey("", []string{"repo"})
	s.QueueContractPublishedCohort(queuedCohort(key, 1, "blocked"))
	q := &s.cohortQueue
	require.Eventually(t, func() bool {
		q.mu.Lock()
		defer q.mu.Unlock()
		return q.busy == 1
	}, 5*time.Second, time.Millisecond)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	closed := make(chan struct{})
	go func() {
		q.closeWithFlush(ctx, s)
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("close did not cancel the write blocked on the gate")
	}
	q.mu.Lock()
	running, busy := q.running, q.busy
	q.mu.Unlock()
	require.False(t, running)
	require.Zero(t, busy)
}

// The stored format names its fields explicitly instead of inheriting the Go
// field names of the graph types.
func TestContractCohortRowFormatIsExplicit(t *testing.T) {
	witnesses, err := encodeCohortWitnesses(queuedCohort("k", 1, "f").Witnesses)
	require.NoError(t, err)
	targets, err := encodeCohortTargets(queuedCohort("k", 1, "f").Targets)
	require.NoError(t, err)
	for _, field := range []string{`"generation_id"`, `"input_fingerprint"`, `"previous_input_version"`, `"accepted"`} {
		require.True(t, strings.Contains(string(witnesses), field), "witness JSON %s lacks %s", witnesses, field)
	}
	require.Contains(t, string(targets), `"payload_generation"`)
	require.NotContains(t, string(witnesses), `"State"`)
}
