package indexer

import (
	"context"
	"time"
)

type initialYieldCopyProbe struct {
	calls  int
	before func()
	err    error
}

func (p *initialYieldCopyProbe) CopyPayloadGeneration(context.Context, int64, int64, string) (GenerationCopyCounts, error) {
	p.calls++
	if p.before != nil {
		p.before()
	}
	return GenerationCopyCounts{}, p.err
}

// shortCopyRetryBackoff keeps the retry count of production with waits a test
// can afford.
var shortCopyRetryBackoff = []time.Duration{
	time.Millisecond, 2 * time.Millisecond, 4 * time.Millisecond, 8 * time.Millisecond, 16 * time.Millisecond,
}
