package graph

import "testing"

// TestDecoratedFromLineReadsReloadedMeta pins that the line is read back
// whatever numeric type a Meta decoder produced.
func TestDecoratedFromLineReadsReloadedMeta(t *testing.T) {
	for _, v := range []any{7, int64(7), float64(7)} {
		n := &Node{Meta: map[string]any{MetaDecoratedFromLine: v}}
		if got := DecoratedFromLine(n); got != 7 {
			t.Errorf("%T: got %d, want 7", v, got)
		}
	}
	if got := DecoratedFromLine(&Node{}); got != 0 {
		t.Errorf("unset: got %d, want 0", got)
	}
}
