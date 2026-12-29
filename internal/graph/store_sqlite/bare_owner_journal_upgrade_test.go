package store_sqlite

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOpenReconcilesBareOwnerJournal(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version int
		legacy  bool
	}{
		{"pre-release v45", 45, true},
		{"version already advanced", 50, true},
		{"current with staged intent", currentSchemaVersion, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f, observation := legacyBareOwner(t)
			if !tc.legacy {
				f.exec(t, "DELETE FROM tracking_intents WHERE checkout_id='target'")
			}
			want, err := f.c.StageBareOwnerTransition(ctx, observation)
			require.NoError(t, err)
			if tc.legacy {
				require.Empty(t, want.StagedTargetIntent)
				f.exec(t, "ALTER TABLE bare_owner_transitions DROP COLUMN staged_target_intent")
			} else {
				require.NotEmpty(t, want.StagedTargetIntent)
			}
			intents, err := f.c.ListTrackingIntents(ctx, observation.Target.CheckoutID)
			require.NoError(t, err)
			if tc.version < currentSchemaVersion {
				useTextEdges(t, f.store.writerDB)
			}
			require.NoError(t, setUserVersion(f.store.writerDB, tc.version))
			require.NoError(t, f.store.Close())

			for range 2 {
				store, err := Open(f.path)
				require.NoError(t, err)
				pending, readErr := store.Catalog().ListPendingBareOwnerTransitions(ctx)
				got, intentErr := store.Catalog().ListTrackingIntents(ctx, observation.Target.CheckoutID)
				require.NoError(t, store.Close())
				require.NoError(t, readErr)
				require.Equal(t, []BareOwnerTransition{want}, pending)
				require.NoError(t, intentErr)
				require.Equal(t, intents, got)
			}
		})
	}
}
