package mcp

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/indexer"
)

func freshSymbolFixture(t *testing.T) (*viewStack, func() error) {
	t.Helper()
	stack := newViewStack(t)
	require.NoError(t, stack.leases.RegisterRepositoryOwner(viewTestOwner()))
	authority := indexer.NewOutputGenerationAuthority(stack.leases)
	advance := func() error {
		receipt, err := authority.Begin(context.Background(), indexer.OutputEntryWatcherDirScan,
			indexer.OutputMutationTarget{Kind: indexer.OutputGenerationLegacy, OwnerKey: "root:" + stack.repoRoot, RepoPrefix: "repo", RootPath: stack.repoRoot})
		if err != nil {
			return err
		}
		if !receipt.Witnessed() {
			return errors.New("fixture mutation lacks source witness")
		}
		return receipt.Complete()
	}
	require.NoError(t, advance())
	stack.srv.freshnessWaiter = &fakeFreshnessWaiter{answer: func(_ int, checkout, root string) (*indexer.CheckoutRefreshTicket, error) {
		return settledTicket(checkout, root, uint64(stack.dirty)), nil
	}}
	return stack, advance
}
