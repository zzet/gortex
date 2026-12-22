package mcp

import "context"

// cancelPollInterval is how many loop iterations pass between context
// checks in a whole-graph handler: often enough that an abandoned call
// stops within a fraction of a second, rarely enough that the check
// never shows up in a profile.
const cancelPollInterval = 256

// cancelPoll lets a long handler loop notice that its call was cancelled
// or ran out of budget. The tool deadline wrapper abandons a handler that
// outruns its budget but cannot stop it; a handler that never looks at
// ctx keeps scanning the whole graph for a caller that has gone.
//
//	poll := newCancelPoll(ctx)
//	for _, n := range nodes {
//		if poll.stop() {
//			return nil, poll.err()
//		}
//		...
//	}
type cancelPoll struct {
	ctx context.Context
	n   uint
}

func newCancelPoll(ctx context.Context) *cancelPoll {
	return &cancelPoll{ctx: ctx}
}

// stop reports whether the context has ended. It checks on the first
// call, so a call cancelled before the loop starts does no work, and then
// once every cancelPollInterval calls.
func (p *cancelPoll) stop() bool {
	if p == nil || p.ctx == nil {
		return false
	}
	p.n++
	if p.n%cancelPollInterval != 1 {
		return false
	}
	return p.ctx.Err() != nil
}

// now checks the context immediately, for the boundaries between phases.
func (p *cancelPoll) now() bool {
	return p != nil && p.ctx != nil && p.ctx.Err() != nil
}

// err is the context's error, for the handler to return.
func (p *cancelPoll) err() error {
	if p == nil || p.ctx == nil {
		return nil
	}
	return p.ctx.Err()
}
