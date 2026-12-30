package tsitter

import "errors"

// ErrStalled is returned when the parser keeps working without moving forward
// in the source. The cause lies in the source, not in the load of the machine.
var ErrStalled = errors.New("tree-sitter: parse makes no progress")

// progress watches how far a parse has come. A few grammars never finish on a
// source that is cut off in the wrong place: the offset stands still while time
// and memory grow until the timeout.
type progress struct {
	next  uint32 // the parse moved if it reached this offset
	still int    // calls since it last moved
	limit int
}

// newProgress returns the watch for a source of size bytes. A normal parse also
// stands still, above all at the end, where tree-sitter balances the finished
// tree in time proportional to its size. The limit is at least 25 times what
// any of 64,379 parses of files from real projects needs.
func newProgress(size int) *progress { return &progress{limit: 200 + size/4} }

// moved takes the offset of one progress call, about every 100 steps of the
// parser, and reports whether the parse may go on.
func (p *progress) moved(offset uint32) bool {
	if offset >= p.next {
		p.next, p.still = offset+1, 0
		return true
	}
	p.still++
	return p.still <= p.limit
}
