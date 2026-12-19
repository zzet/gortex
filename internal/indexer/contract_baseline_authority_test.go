//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graphview"
)

// A closed output authority still refuses the baseline. A raw-source mutation
// alone no longer does: the baseline holds no base pin, and the pending input
// state is its only fence, so it certifies the namespace and leaves the
// caller's own pin to report the movement it observed.
func TestContractBaselineAuthorityRefusesClosedAndIgnoresRawSourceMovement(t *testing.T) {
	for _, mode := range []string{"closed", "source_changed"} {
		t.Run(mode, func(t *testing.T) {
			options, pin, authority := contractBaselineAuthorityFixture(t)
			require.NoError(t, pin.ValidateAcceptedCurrent())
			before, found, err := options.Store.ContractInputStateContext(t.Context(), "fixture", "")
			require.NoError(t, err)
			require.True(t, found)
			if mode == "closed" {
				authority.Close()
			} else {
				changed := false
				options.Yield = func(ctx context.Context) error {
					if !changed {
						changed = true
						lease, err := options.Materializer.Leases.AcquireBaseCorpusMutation(ctx, "fixture", options.MultiIndexer.repoRootPath("fixture"))
						if err != nil {
							return err
						}
						err = lease.Complete("newer-accepted-source")
						lease.Release()
						if err != nil {
							return err
						}
					}
					return ctx.Err()
				}
			}
			err = reconcilePrimaryContractBaseline(t.Context(), options, "fixture")
			if mode == "closed" {
				require.ErrorIs(t, err, ErrOutputMutationAuthorityClosed)
				require.Zero(t, authority.Stats().Issued)
				require.NoError(t, pin.ValidateAcceptedCurrent())
			} else {
				require.NoError(t, err, "raw-source movement without an input-state move does not refuse the baseline")
				require.ErrorIs(t, pin.ValidateAcceptedCurrent(), graphview.ErrBaseCorpusChanged, "the caller's own pin still observes the movement")
				require.Equal(t, authority.Stats().Issued, authority.Stats().Settled)
				require.Zero(t, authority.Stats().LiveOwners)
			}
			baseline, err := options.Store.ContractBoundaryReceiptBaselineContext(t.Context(), "fixture", "")
			require.NoError(t, err)
			state, found, err := options.Store.ContractInputStateContext(t.Context(), "fixture", "")
			require.NoError(t, err)
			require.True(t, found)
			inputs, err := options.Materializer.CaptureContractInputs(t.Context(), nil, "fixture", "")
			require.NoError(t, err)
			if mode == "closed" {
				require.Nil(t, baseline, "refused reconstruction cannot certify a baseline")
				require.Equal(t, before, state, "closed authority cannot mutate the input identity")
				require.False(t, inputs.State.Accepted, "refused reconstruction is not contract-ready")
			} else {
				require.NotNil(t, baseline, "the unmoved pending input state certifies the namespace")
				require.True(t, state.Accepted)
				require.True(t, inputs.State.Accepted)
			}
		})
	}
}

func TestContractBaselineOutputReceiptSettlesOnPanic(t *testing.T) {
	options, pin, authority := contractBaselineAuthorityFixture(t)
	require.PanicsWithValue(t, "baseline panic", func() {
		_ = options.MultiIndexer.withRepositoryMutationLanes(t.Context(), []string{"fixture"}, func() error {
			return options.MultiIndexer.withContractBaselineOutput(t.Context(), options.Store, "fixture", OutputEntryContractBaseline, func() error {
				require.NoError(t, pin.ValidateAcceptedCurrent())
				panic("baseline panic")
			})
		})
	})
	stats := authority.Stats()
	require.Equal(t, uint64(1), stats.Entries[OutputEntryContractBaseline])
	require.Equal(t, stats.Issued, stats.Settled)
	require.Zero(t, stats.LiveOwners)
	require.Zero(t, stats.Witnessed)
	require.NoError(t, pin.ValidateAcceptedCurrent())
}
