package rerank

import (
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func TestBindingDemotion(t *testing.T) {
	g := newTestGraph()
	param := candidateFor(mustNode(g, "a.go::F#param:idx", "idx", graph.KindParam), 0, -1)
	local := candidateFor(mustNode(g, "a.go::F#local:idx@+1", "idx", graph.KindLocal), 0, -1)
	fn := candidateFor(mustNode(g, "a.go::idx", "idx", graph.KindFunction), 0, -1)

	for name, c := range map[string]*Candidate{"param": param, "local": local} {
		if got := bindingDemotion("idx", c); got != demoteBinding {
			t.Errorf("%s demotion = %v, want %v", name, got, demoteBinding)
		}
		// A query spelling the binding's own ID asks for the binding.
		if got := bindingDemotion("a.go::F#param:idx", c); got != 1.0 {
			t.Errorf("%s ID query demotion = %v, want 1", name, got)
		}
	}
	if got := bindingDemotion("idx", fn); got != 1.0 {
		t.Errorf("function demotion = %v, want 1", got)
	}
	if got := bindingDemotion("idx", nil); got != 1.0 {
		t.Errorf("nil demotion = %v, want 1", got)
	}
}
