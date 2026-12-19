package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func runCachedContractFixture(t *testing.T, f *contractJobFixture, p **contractDeltaCache) ContractFollowupReport {
	t.Helper()
	f.layers++
	report, err := runFixtureContractJob(t, f.options, contractFixtureJob{layer: f.layers, cache: p, logger: f.logger, epoch: f.epoch.Load, wait: f.waitPublished, adjust: f.adjust})
	require.NoError(t, err)
	require.True(t, report.Published)
	require.NotNil(t, *p)
	require.True(t, (*p).complete)
	return report
}
