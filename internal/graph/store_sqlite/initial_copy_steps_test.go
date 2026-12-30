package store_sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

// Interrupt different transactions, not just an empty first attempt. The
// second interruption must see durable progress made after the first.
func TestInitialCopyKeepsPagesAcrossHeartbeatsAndForeignEdits(t *testing.T) {
	f, view := newCatalogAdmissionRefFixture(t)
	seedCatalogAdmissionBuild(t, f, view, "heartbeat")
	s := f.s
	s.stopCheckpointLoop()
	seedGenerationZero(t, s, copyFixtureRepo, 1200, 2400)
	baseline := reservedGeneration(t, s, "reference")
	want, err := s.CopyPayloadGeneration(t.Context(), 0, baseline, copyFixtureRepo)
	require.NoError(t, err)
	to := reservedGeneration(t, s, "stepped")
	// Keep an older snapshot across every page, the competing writes,
	// and publication. It must not be needed to make copy progress.
	reader, err := s.db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer reader.Rollback()
	var visible int
	require.NoError(t, reader.QueryRow("SELECT count(*) FROM nodes WHERE view_gen=?", to).Scan(&visible))
	require.Zero(t, visible)
	w := captureInitialWitness(t, s, copyFixtureRepo)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	written := make(chan error, 1)
	var calls int
	restore := s.SetInitialCopyHookForTest(func(step context.Context) {
		calls++
		switch calls {
		case 2, 6:
			stamp := int64(calls)
			go func() { written <- f.c.TouchRefViewBuild(ctx, "heartbeat", "heartbeat-token", stamp) }()
		case 4:
			go func() {
				written <- s.AddBatchChecked([]*graph.Node{{ID: "other/file.go::Added", Name: "Added", RepoPrefix: "other", FilePath: "other/file.go", Kind: graph.KindFunction}}, nil)
			}()
		default:
			return
		}
		<-step.Done()
	})
	defer restore()
	var yields []GenerationCopyYield
	got, err := s.CopyPayloadGenerationCooperatively(ctx, to, w, func(y *GenerationCopyYield) {
		require.NoError(t, <-written)
		require.Positive(t, y.Rows)
		require.NotEmpty(t, y.Operation)
		require.NotEmpty(t, y.Writer)
		if len(yields) > 0 {
			require.Greater(t, y.Steps, yields[len(yields)-1].Steps)
		}
		yields = append(yields, *y)
	})
	require.NoError(t, err)
	require.Len(t, yields, 3)
	require.Contains(t, yields[0].Writer, "TouchRefViewBuild")
	require.Contains(t, yields[1].Writer, "AddBatch")
	require.Equal(t, want, got)
	require.NotNil(t, s.GetNode("other/file.go::Added"))
	require.Nil(t, s.AtGeneration(to).GetNode("other/file.go::Added"))
	require.ErrorIs(t, s.PublishPayloadGeneration(ctx, to, 123), ErrPayloadGenerationIncomplete)
	require.NoError(t, s.PublishPayloadGenerationWithInputWitness(ctx, to, 124, w))
	require.NoError(t, reader.QueryRow("SELECT count(*) FROM nodes WHERE view_gen=?", to).Scan(&visible))
	require.Zero(t, visible)
	require.NoError(t, reader.Rollback())
	for _, table := range append(payloadSweepTables(), "nodes", "edges") {
		require.Equal(t, generationRows(t, s, table, baseline, copyFixtureRepo), generationRows(t, s, table, to, copyFixtureRepo), table)
	}
	for _, m := range generationFTSDocidMaps {
		require.Equal(t, ftsDocuments(t, s, m, baseline, copyFixtureRepo), ftsDocuments(t, s, m, to, copyFixtureRepo), m.fts)
	}
}

func TestInitialCopyRejectsReplacedEdgeBetweenPages(t *testing.T) {
	s := openCatalogStore(t)
	s.stopCheckpointLoop()
	seedGenerationZero(t, s, copyFixtureRepo, 1200, 2400)
	to := reservedGeneration(t, s, "replace-edge")
	w := captureInitialWitness(t, s, copyFixtureRepo)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	calls := 0
	changed := make(chan error, 1)
	restore := s.SetInitialCopyHookForTest(func(step context.Context) {
		calls++
		if calls != 2 {
			return
		}
		go func() {
			s.writeMu.Lock()
			defer s.writeMu.Unlock()
			_, err := s.writerDB.ExecContext(ctx, `UPDATE edges SET line=line+1000000 WHERE id=(SELECT min(id) FROM edges WHERE view_gen=0)`)
			changed <- err
		}()
		<-step.Done()
	})
	defer restore()
	counts, err := s.CopyPayloadGenerationCooperatively(ctx, to, w, func(*GenerationCopyYield) { require.NoError(t, <-changed) })
	require.ErrorIs(t, err, ErrPayloadInputChanged)
	require.Positive(t, counts.Rows)
	require.ErrorIs(t, s.PublishPayloadGeneration(ctx, to, 100), ErrPayloadGenerationIncomplete)
}

func TestInitialCopyCrashFencesPartialGeneration(t *testing.T) {
	s := openCatalogStore(t)
	path := s.dbPath
	seedGenerationZero(t, s, copyFixtureRepo, 1200, 2400)
	to := reservedGeneration(t, s, "lost-cursor")
	w, err := s.CaptureInitialCopyWitness(t.Context(), copyFixtureRepo)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	restore := s.SetInitialCopyHookForTest(func(context.Context) {
		calls++
		if calls == 2 {
			cancel()
		}
	})
	counts, err := s.CopyPayloadGenerationCooperatively(ctx, to, w, nil)
	restore()
	require.ErrorIs(t, err, context.Canceled)
	require.Positive(t, counts.Rows)
	require.NoError(t, s.Close())
	reopened, err := Open(path)
	require.NoError(t, err)
	defer reopened.Close()
	_, _, _, err = reopened.JoinPayloadBuildFlight(t.Context(), to, true)
	require.ErrorIs(t, err, ErrInitialCopyAbandoned)
	row, found, err := reopened.Catalog().GetViewGeneration(t.Context(), to)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, ViewGenerationFailed, row.State)
	require.NoError(t, reopened.RetirePayloadGeneration(t.Context(), to, nil))
	require.Zero(t, rawGenerationRowCount(t, reopened, "nodes", to))
	require.Zero(t, rawGenerationRowCount(t, reopened, "generation_producer_completeness", to))
	require.EqualValues(t, 1200, rawGenerationRowCount(t, reopened, "nodes", 0))
}

func TestInitialCopyFailedCommitIsNotAYield(t *testing.T) {
	s := openCatalogStore(t)
	seedGenerationZero(t, s, copyFixtureRepo, 2, 1)
	to := reservedGeneration(t, s, "commit-error")
	_, err := s.writerDB.Exec(`CREATE TABLE copy_parent(id INTEGER PRIMARY KEY);
 CREATE TABLE copy_child(parent INTEGER REFERENCES copy_parent(id) DEFERRABLE INITIALLY DEFERRED);
 CREATE TRIGGER reject_copy BEFORE INSERT ON nodes WHEN NEW.view_gen>0 BEGIN INSERT INTO copy_child(parent) VALUES (9); END`)
	require.NoError(t, err)
	w := captureInitialWitness(t, s, copyFixtureRepo)
	counts, err := s.CopyPayloadGenerationCooperatively(t.Context(), to, w, nil)
	require.ErrorContains(t, err, "FOREIGN KEY")
	require.False(t, errors.Is(err, ErrGenerationCopyYielded))
	require.Zero(t, counts)
	require.Zero(t, rawGenerationRowCount(t, s, "nodes", to))
	require.NoError(t, s.SetFileMtime("other", "after.go", 1))
}

func TestInitialCopyWaitsForWALWithoutHoldingWriter(t *testing.T) {
	s := openCatalogStore(t)
	s.stopCheckpointLoop()
	seedGenerationZero(t, s, copyFixtureRepo, 2, 1)
	to := reservedGeneration(t, s, "wal-busy")
	w := captureInitialWitness(t, s, copyFixtureRepo)
	s.walReclaim.mu.Lock()
	s.walReclaim.stats.ThresholdBytes, s.walReclaim.stats.CeilingBytes = 1, 2
	s.walReclaim.mu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	copied := make(chan error, 1)
	go func() { _, err := s.CopyPayloadGenerationCooperatively(ctx, to, w, nil); copied <- err }()
	require.Eventually(t, func() bool { return s.warmupWALWaiters.Load() > 0 }, time.Second, time.Millisecond)
	require.NoError(t, s.SetFileMtime("other", "while-waiting.go", 1))
	cancel()
	require.ErrorIs(t, <-copied, context.Canceled)
	require.Zero(t, rawGenerationRowCount(t, s, "nodes", to))
}
