package main

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"go.uber.org/zap"
)

func TestDaemonMigrationPhaseCoversRemainingOpen(t *testing.T) {
	r := newDaemonStartupReporterWithWriter(zap.NewNop(), func(daemon.RuntimeState) error { return nil })
	defer r.Stop()
	state := func() daemon.RuntimeState { r.mu.Lock(); defer r.mu.Unlock(); return r.state }
	require.Equal(t, daemon.StartupOpeningStore, state().StartupPhase)
	r.StoreOpened()
	require.Equal(t, daemon.StartupOpeningStore, state().StartupPhase, "ordinary opens do not invent a migration")
	r.ObserveMigration(store_sqlite.MigrationProgress{Phase: store_sqlite.MigrationStarted, Version: 44, Name: "actual last step"})
	r.ObserveMigration(store_sqlite.MigrationProgress{Phase: store_sqlite.MigrationFinished, Version: 44, Name: "actual last step"})
	require.Equal(t, daemon.StartupMigrating, state().StartupPhase, "step completion is before transaction commit, index recreation and schema stamping")
	require.Equal(t, 44, state().MigrationVersion)
	r.StoreOpened()
	require.Equal(t, daemon.StartupOpeningStore, state().StartupPhase)
	require.Zero(t, state().MigrationVersion)
	require.Empty(t, state().MigrationName)
	r.Serving("owned.sqlite")
	require.Equal(t, daemon.StartupServing, state().StartupPhase)
	require.Zero(t, state().MigrationVersion)
	require.Empty(t, state().MigrationName)
	r.Fail(errors.New("owned startup failure"))
	require.Equal(t, daemon.StartupFailed, state().StartupPhase)
}

func TestDaemonReportsHowFarAStoreUpgradeIs(t *testing.T) {
	r := newDaemonStartupReporterWithWriter(zap.NewNop(), func(daemon.RuntimeState) error { return nil })
	defer r.Stop()
	_, _, upgrading := r.progress()
	require.False(t, upgrading)
	r.ObserveMigration(store_sqlite.MigrationProgress{Phase: store_sqlite.MigrationStarted, Version: 51, Name: "a long step"})
	text, percent, upgrading := r.progress()
	require.True(t, upgrading)
	require.Equal(t, "migrating schema v51 (a long step)", text)
	require.Zero(t, percent)
	r.ObserveMigration(store_sqlite.MigrationProgress{Phase: store_sqlite.MigrationProgressed, Version: 51, Detail: "copying edges, 5 of 10 rows", Percent: 30})
	text, percent, _ = r.progress()
	require.Equal(t, "migrating schema v51 (a long step): copying edges, 5 of 10 rows, 30%", text)
	require.Equal(t, 30, percent)

	d := &migrationMetadataDispatcher{reporter: r, declaredRepos: &indexer.MultiIndexer{}}
	health := string(d.indexHealth([]byte(`{"id":1}`), t.TempDir()))
	require.Contains(t, health, `\"percent\":30`)
	require.Contains(t, health, "copying edges, 5 of 10 rows")

	require.NoError(t, r.context.Err())
	r.Cancel()
	require.Error(t, r.context.Err(), "stopping the daemon stops the upgrade")
	r.ObserveMigration(store_sqlite.MigrationProgress{Phase: store_sqlite.MigrationFailed, Version: 51, Error: fmt.Errorf("copy edges: %w", context.Canceled)})
	_, _, upgrading = r.progress()
	require.True(t, upgrading, "a stop is not a failed upgrade")
	r.StoreOpened()
	_, _, upgrading = r.progress()
	require.False(t, upgrading)
}
