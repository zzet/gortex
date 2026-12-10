package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestConnectionPoolBoundsPerConnectionMemory(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "store.sqlite"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	expectedMax := runtime.NumCPU()
	if expectedMax > sqliteMaxOpenConns {
		expectedMax = sqliteMaxOpenConns
	}
	if got := store.db.Stats().MaxOpenConnections; got != expectedMax {
		t.Fatalf("MaxOpenConnections = %d, want %d", got, expectedMax)
	}

	// Hold every allowed connection concurrently, then return them together.
	// The interactive pool retains its full configured ceiling while warm.
	stopStoreBackgroundReaders(store)
	ctx := context.Background()
	conns := make([]*sql.Conn, 0, expectedMax)
	for range expectedMax {
		conn, err := store.db.Conn(ctx)
		if err != nil {
			t.Fatalf("Conn: %v", err)
		}
		conns = append(conns, conn)
	}
	for _, conn := range conns {
		if err := conn.Close(); err != nil {
			t.Fatalf("close connection: %v", err)
		}
	}

	stats := store.db.Stats()
	if stats.Idle != expectedMax {
		t.Fatalf("idle connections = %d, want %d", stats.Idle, expectedMax)
	}
}

func TestOpenClosesInteractiveReadPoolWhenBackgroundOpenFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "failed-reader.sqlite")
	backgroundErr := errors.New("injected background reader open failure")
	var interactive *sql.DB
	var firstGate *sqliteReadGate
	t.Setenv("GORTEX_SQLITE_READ_GATE", "on")
	store, err := Open(path, func(opts *openOptions) {
		opts.openReadPool = func(path string, gate *sqliteReadGate, maxOpen int) (*sql.DB, error) {
			if interactive != nil {
				require.Same(t, firstGate, gate)
				require.Equal(t, sqliteBackgroundMaxOpenConns, maxOpen)
				return nil, backgroundErr
			}
			require.NotNil(t, gate)
			firstGate = gate
			var err error
			interactive, err = openSQLiteReadPool(path, gate, maxOpen)
			return interactive, err
		}
	})
	require.ErrorIs(t, err, backgroundErr)
	require.Nil(t, store)
	require.NotNil(t, interactive)
	require.Error(t, interactive.PingContext(t.Context()), "partially opened pool must have closed")

	reopened, err := Open(path)
	require.NoError(t, err)
	require.NoError(t, reopened.Close())
}
