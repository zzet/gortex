package store_sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// insertRawCheckout registers one family and one automatic checkout straight
// into an older store's tables, as that release's reconciler would have.
func insertRawCheckout(t *testing.T, db *sql.DB, checkoutID, incarnation string) {
	t.Helper()
	_, err := db.Exec(`INSERT OR IGNORE INTO repository_families (family_id, common_dir_identity, state)
		VALUES ('family-use', '/repo/.git', 'family_ready')`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO checkouts
		(checkout_id, incarnation, family_id, root_path, git_dir, admin_name, state, desired_mode, effective_mode)
		VALUES (?, ?, 'family-use', '/repo-' || ?, '/repo/.git/worktrees/' || ?, ?, ?, ?, ?)`,
		checkoutID, incarnation, checkoutID, checkoutID, checkoutID,
		string(CheckoutStateReady), string(CheckoutModeAutomatic), string(CheckoutModeAutomatic))
	require.NoError(t, err)
}

// An upgrade from every released store adds checkout_use and counts each
// registered checkout as used at the upgrade; running the step again changes
// nothing.
func TestMigrateSchemaToCheckoutUse(t *testing.T) {
	ctx := context.Background()
	for _, fixture := range loadUpgradeSchemaFixtures(t) {
		t.Run(fmt.Sprintf("v%d", fixture.version), func(t *testing.T) {
			path := buildUpgradeFixtureStore(t, fixture, upgradeFixtureSmallScale, t.TempDir())
			withRawDB(t, path, func(db *sql.DB) { insertRawCheckout(t, db, "checkout-a", "incarnation-a") })
			before := time.Now().Unix()
			s, err := Open(path)
			require.NoError(t, err)
			uses, err := s.Catalog().ListCheckoutUse(ctx)
			require.NoError(t, err)
			require.Contains(t, uses, "checkout-a")
			seeded := uses["checkout-a"].LastUsedAt
			require.GreaterOrEqual(t, seeded, before, "the upgrade counts as a use")
			require.Equal(t, "incarnation-a", uses["checkout-a"].Incarnation)
			require.NoError(t, s.Close())
			require.Equal(t, currentSchemaVersion, rawUserVersion(t, path))

			withRawDB(t, path, func(db *sql.DB) {
				for range 2 {
					tx, err := db.Begin()
					require.NoError(t, err)
					require.NoError(t, createCheckoutUse(tx), "the step is idempotent")
					require.NoError(t, tx.Commit())
				}
				var rows int
				var at int64
				require.NoError(t, db.QueryRow(`SELECT COUNT(*), MAX(last_used_at) FROM checkout_use`).Scan(&rows, &at))
				require.Equal(t, 1, rows)
				require.Equal(t, seeded, at, "a repeated step keeps the recorded use")
			})
		})
	}
}

// Recorded use only moves forward for an incarnation, restarts for a new one,
// and is never read for a checkout that no longer matches it.
func TestCheckoutUseIsMonotonicAndFencedByIncarnation(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "store.sqlite")
	s, err := Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	withRawDB(t, path, func(db *sql.DB) { insertRawCheckout(t, db, "checkout-a", "incarnation-a") })
	c := s.Catalog()

	written, err := c.RecordCheckoutUse(ctx, map[string]int64{"checkout-a": 2000, "checkout-gone": 2000})
	require.NoError(t, err)
	require.Equal(t, 1, written, "an unregistered checkout is skipped")
	_, err = c.RecordCheckoutUse(ctx, map[string]int64{"checkout-a": 1000})
	require.NoError(t, err)
	uses, err := c.ListCheckoutUse(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(2000), uses["checkout-a"].LastUsedAt, "a late write does not move use backwards")

	require.NoError(t, c.RecordCheckoutDirtySeen(ctx, "checkout-a", "fingerprint-1", 3000))
	require.NoError(t, c.RecordCheckoutDirtySeen(ctx, "checkout-a", "fingerprint-1", 4000))
	uses, err = c.ListCheckoutUse(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(3000), uses["checkout-a"].LastDirtySeenAt, "the first sighting of a state is kept")
	require.NoError(t, c.RecordCheckoutDirtySeen(ctx, "checkout-a", "fingerprint-2", 5000))
	uses, err = c.ListCheckoutUse(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(5000), uses["checkout-a"].LastDirtySeenAt, "a new state is a new sighting")
	require.Equal(t, int64(2000), uses["checkout-a"].LastUsedAt, "a sighting leaves use alone")

	// The checkout is recreated: the old incarnation's record is not its use.
	withRawDB(t, path, func(db *sql.DB) {
		_, err := db.Exec(`UPDATE checkouts SET incarnation = 'incarnation-b' WHERE checkout_id = 'checkout-a'`)
		require.NoError(t, err)
	})
	uses, err = c.ListCheckoutUse(ctx)
	require.NoError(t, err)
	require.NotContains(t, uses, "checkout-a", "a record of an earlier incarnation is not read")
	_, err = c.RecordCheckoutUse(ctx, map[string]int64{"checkout-a": 1500})
	require.NoError(t, err)
	uses, err = c.ListCheckoutUse(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(1500), uses["checkout-a"].LastUsedAt, "a new incarnation starts its own record")
	require.Zero(t, uses["checkout-a"].LastDirtySeenAt)
}

// While another write holds the store, a record that can wait is refused at
// once instead of queuing, and the store is free again afterwards.
func TestRecordCheckoutUseUnlessBusy(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "store.sqlite")
	s, err := Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	withRawDB(t, path, func(db *sql.DB) { insertRawCheckout(t, db, "checkout-a", "incarnation-a") })
	c := s.Catalog()

	s.writeMu.Lock()
	_, err = c.RecordCheckoutUseUnlessBusy(ctx, map[string]int64{"checkout-a": 2000})
	s.writeMu.Unlock()
	require.ErrorIs(t, err, ErrWriterBusy)

	written, err := c.RecordCheckoutUseUnlessBusy(ctx, map[string]int64{"checkout-a": 2000})
	require.NoError(t, err)
	require.Equal(t, 1, written)
	require.False(t, s.writeMu.held())
	uses, err := c.ListCheckoutUse(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(2000), uses["checkout-a"].LastUsedAt)
}
