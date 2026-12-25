package resolver

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/zzet/gortex/internal/graph"
)

// TestCFnPointerDispatch_StructInHeader is the usual shape of C indirection:
// the struct is in a header, one file fills it in and another calls through it.
func TestCFnPointerDispatch_StructInHeader(t *testing.T) {
	g := loadCSources(t, map[string]string{
		"driver.h": "struct driver { const char *name; int (*open)(int); };\n" +
			"typedef struct { int (*flush)(int); } sink_t;\n",
		"disk.c": "#include \"driver.h\"\n" +
			"static int disk_open(int n) { return n; }\n" +
			"static int disk_flush(int n) { return n; }\n" +
			"struct driver disk = { .name = \"disk\", .open = disk_open };\n" +
			"void init(sink_t *s) { s->flush = disk_flush; }\n",
		"core.c": "#include \"driver.h\"\n" +
			"int start(struct driver *d) { return d->open(1); }\n" +
			"int finish(sink_t *s) { return s->flush(1); }\n" +
			"int other(struct unrelated *u) { return u->open(1); }\n",
	})

	assert.Equal(t, 2, ResolveFnPointerDispatch(g))
	assert.NotNil(t, synthFnPtrEdge(g, "core.c::start", "disk.c::disk_open"))
	assert.NotNil(t, synthFnPtrEdge(g, "core.c::finish", "disk.c::disk_flush"))
	assert.Nil(t, synthFnPtrEdge(g, "core.c::other", "disk.c::disk_open"))
}

// TestCFnPointerDispatch_FieldNamedLikeAFunction checks that a call through a
// slot nobody registers does not end up at a function that shares its name.
func TestCFnPointerDispatch_FieldNamedLikeAFunction(t *testing.T) {
	g := loadCSources(t, map[string]string{
		"driver.h": "struct driver { int (*open)(int); };\n",
		"core.c": "#include \"driver.h\"\n" +
			"int open(int n) { return n; }\n" +
			"int start(struct driver *d) { return d->open(1); }\n",
	})
	New(g).ResolveAll()
	RunFrameworkSynthesizers(g)

	var calls []string
	for _, e := range g.GetOutEdges("core.c::start") {
		if e.Kind == graph.EdgeCalls {
			calls = append(calls, e.To)
		}
	}
	assert.Equal(t, []string{"unresolved::*.open"}, calls)
}
