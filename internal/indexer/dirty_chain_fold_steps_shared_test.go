package indexer

import (
	"context"
	"errors"
)

// errFakeYielded stands in for the store giving a step back to an edit.
var errFakeYielded = errors.New("fake: step yielded to an edit")

// fakeChainFold is a fold of rows rows in the store, stepped by stepRows; the
// steps listed in yieldAt are given back to an edit once each.
type fakeChainFold struct {
	rows, copied, stepRows, calls int
	yieldAt                       map[int]bool
	released                      bool
	abandoned                     bool
}

func (f *fakeChainFold) Step(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	f.calls++
	if f.yieldAt[f.calls] {
		return false, errFakeYielded
	}
	f.copied += min(f.stepRows, f.rows-f.copied)
	return f.copied >= f.rows, nil
}
func (f *fakeChainFold) Release(context.Context) error { f.released = true; return nil }
func (f *fakeChainFold) Abandon(context.Context) error { f.abandoned = true; return nil }

// fakeFoldBackend records rebases.
type fakeFoldBackend struct {
	rebases [][3]int64
	fail    error
}

func (b *fakeFoldBackend) BeginChainFold(context.Context, []int64, int64, string) (chainFoldSteps, error) {
	return &fakeChainFold{}, nil
}
func (b *fakeFoldBackend) StepRetryable(err error) bool { return errors.Is(err, errFakeYielded) }

func (b *fakeFoldBackend) RebaseViewGeneration(_ context.Context, id, from, to int64) error {
	if b.fail != nil {
		return b.fail
	}
	b.rebases = append(b.rebases, [3]int64{id, from, to})
	return nil
}
