package indexer

import (
	"context"
	"errors"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

type yieldingBeginBackend struct {
	fakeFoldBackend
	failures int
	failure  error
	calls    int
	fold     *fakeChainFold
}

func (b *yieldingBeginBackend) BeginChainFold(context.Context, []int64, int64, string) (chainFoldSteps, error) {
	b.calls++
	if b.failures < 0 || b.calls <= b.failures {
		return nil, b.failure
	}
	return b.fold, nil
}
func (*yieldingBeginBackend) StepRetryable(err error) bool {
	return errors.Is(err, store_sqlite.ErrChainFoldYielded) || errors.Is(err, store_sqlite.ErrChainFoldWALMark)
}
