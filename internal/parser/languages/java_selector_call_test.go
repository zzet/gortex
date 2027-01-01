package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

// A selector call `x.foo()` must emit exactly one call edge carrying the
// receiver_type — not also a receiver-less plain-call edge. The two would
// collide on the edge key (which excludes Meta) and the receiver-less one would
// clobber the receiver_type, so the resolver would lose the type hint.
func TestJavaExtractor_SelectorCallNoDuplicateEdge(t *testing.T) {
	src := []byte(`public class T {
    private final Dep dep;
    void run() {
        dep.doWork();
        bare();
    }
}
`)
	e := NewJavaExtractor()
	result, err := e.Extract("T.java", src)
	require.NoError(t, err)

	var doWork []*graph.Edge
	var sawBare bool
	for _, ed := range edgesOfKind(result.Edges, graph.EdgeCalls) {
		switch ed.To {
		case "unresolved::*.doWork":
			doWork = append(doWork, ed)
		case "unresolved::*.bare":
			sawBare = true
		}
	}
	require.Len(t, doWork, 1, "a selector call must emit exactly one call edge, not a receiver-less duplicate")
	rt, _ := doWork[0].Meta["receiver_type"].(string)
	assert.Equal(t, "Dep", rt, "the surviving selector edge must keep its receiver_type")
	assert.True(t, sawBare, "a true bare call still emits its plain-call edge")
}

func TestJavaCallArgumentCount(t *testing.T) {
	src := []byte(`class T {
    void run() {
        dep.zero(/* no arguments */);
        bare(1, // not an argument
             2);
        dep.apply((x, y) -> x + y, other(1, 2), this::run);
    }
}
`)
	result, err := NewJavaExtractor().Extract("T.java", src)
	require.NoError(t, err)
	got := make(map[string]any)
	for _, e := range edgesOfKind(result.Edges, graph.EdgeCalls) {
		got[e.To] = e.Meta["java_arg_count"]
	}
	assert.Equal(t, 0, got["unresolved::*.zero"])
	assert.Equal(t, 2, got["unresolved::*.bare"])
	assert.Equal(t, 3, got["unresolved::*.apply"])
}
