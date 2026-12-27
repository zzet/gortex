package graph

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

// staleFamilies refreshes one family of indexes at each call until none is left.
type staleFamilies struct {
	PlannerStatsFreshener
	left, calls int
	err         error
}

func (f *staleFamilies) EnsurePlannerStatsFresh(context.Context) (PlannerStatsFreshness, error) {
	f.calls++
	if f.left == 0 || f.err != nil {
		return PlannerStatsFreshness{}, f.err
	}
	f.left--
	return PlannerStatsFreshness{Refreshed: true}, nil
}

// One boundary refreshes every family that is due. What was deferred or failed
// waits for the next one, and a store that stays stale cannot hold a boundary.
func TestMaybeEnsurePlannerStatsFreshLooksAgainAfterARefresh(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stale int
		err   error
		calls int
	}{
		{"nothing is stale, or the refresh was deferred", 0, nil, 1},
		{"the nodes", 1, nil, 2},
		{"the nodes and the edges", 2, nil, 3},
		{"a store that stays stale", 100, nil, 3},
		{"a refresh that fails", 2, errors.New("no statistics"), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &staleFamilies{left: tc.stale, err: tc.err}
			MaybeEnsurePlannerStatsFresh(t.Context(), f)
			require.Equal(t, tc.calls, f.calls)
		})
	}
	MaybeEnsurePlannerStatsFresh(t.Context(), "a store without statistics")
}
