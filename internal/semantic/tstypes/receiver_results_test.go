package tstypes

import (
	"reflect"
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

// A call whose receiver is typed through the declared result of an in-repo
// callable records that callable and the result it declared, so a build that
// reuses the edge without running the analysis can tell when the change
// re-typed it. A receiver typed without going through a result records
// nothing.
func TestKotlin_CallRecordsTheResultsItsReceiverWentThrough(t *testing.T) {
	g, dir := buildFixture(t, map[string]string{
		"Service.kt": `class Worker {
    fun start() {}
    fun again(): Worker { return this }
}

class Service {
    fun next(): Worker { return Worker() }
}

fun make(): Worker { return Worker() }
`,
		"Run.kt": `fun chained(s: Service) {
    s.next().start()
}

fun deeper(s: Service) {
    s.next().again().start()
}

fun bare() {
    make().start()
}

fun direct(s: Service, w: Worker) {
    s.next()
    w.start()
}
`,
	})
	p := NewProvider(KotlinSpec(), zap.NewNop())
	if _, err := p.Enrich(g, dir); err != nil {
		t.Fatal(err)
	}
	next := nodeByNameKind(t, g, "next", graph.KindMethod)
	again := nodeByNameKind(t, g, "again", graph.KindMethod)
	start := nodeByNameKind(t, g, "start", graph.KindMethod)
	var makeID string
	for _, n := range g.FindNodesByName("make") {
		if n.Kind == graph.KindFunction {
			makeID = n.ID
		}
	}
	if makeID == "" {
		t.Fatal("no make function in the fixture")
	}
	for _, tc := range []struct {
		caller, to string
		want       map[string]any
	}{
		{"chained", start.ID, map[string]any{next.ID: "Worker"}},
		{"deeper", start.ID, map[string]any{next.ID: "Worker", again.ID: "Worker"}},
		{"bare", start.ID, map[string]any{makeID: "Worker"}},
		{"direct", next.ID, nil},
		{"direct", start.ID, nil},
	} {
		caller := nodeByNameKind(t, g, tc.caller, graph.KindFunction)
		e := callEdgeTo(g, caller.ID, tc.to)
		if e == nil {
			t.Errorf("%s does not call %s; edges: %v", tc.caller, tc.to, g.GetOutEdges(caller.ID))
			continue
		}
		got, _ := e.Meta[graph.MetaReceiverResults].(map[string]any)
		if !reflect.DeepEqual(got, tc.want) && (len(got) != 0 || len(tc.want) != 0) {
			t.Errorf("%s -> %s records %v, want %v", tc.caller, tc.to, got, tc.want)
		}
	}
}
