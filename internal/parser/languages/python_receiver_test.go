package languages

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

// pyCallReceiverTypes maps `unresolved::*.<method>` → receiver_type for
// every method-call edge that carries one.
func pyCallReceiverTypes(edges []*graph.Edge) map[string]string {
	out := map[string]string{}
	for _, e := range edges {
		if e.Kind != graph.EdgeCalls || e.Meta == nil {
			continue
		}
		rt, ok := e.Meta["receiver_type"].(string)
		if !ok || rt == "" {
			continue
		}
		out[e.To] = rt
	}
	return out
}

func TestPyReceiver_SelfAndClsBindToEnclosingClass(t *testing.T) {
	src := []byte(`class Console:
    def render(self):
        pass

    def show(self):
        self.render()

    @classmethod
    def build(cls):
        cls.render()


def free_function(self):
    # self outside a class names nothing bindable.
    self.render()
`)
	e := NewPythonExtractor()
	result, err := e.Extract("console.py", src)
	require.NoError(t, err)

	recv := pyCallReceiverTypes(result.Edges)
	assert.Equal(t, "Console", recv["unresolved::*.render"],
		"self./cls. calls must bind to the class they are written in")

	// The module-level `self.render()` has no enclosing class, so it must
	// not invent one — but it must still produce a call edge.
	var renderCalls int
	for _, ed := range result.Edges {
		if ed.Kind == graph.EdgeCalls && ed.To == "unresolved::*.render" {
			renderCalls++
		}
	}
	assert.Equal(t, 3, renderCalls, "every self/cls call site emits an edge")
}

// TestPyReceiver_ClassNamedCallsBindToDeclaringClass: a call that names a
// class of the same file (`Pos.from_dict(d)`) binds to that class's method
// when the class declares it itself. An inherited method
// (`Leg.from_dict`) and a class from elsewhere (`Other.from_dict`) stay
// untyped, as before.
func TestPyReceiver_ClassNamedCallsBindToDeclaringClass(t *testing.T) {
	src := []byte(`class Pos:
    @classmethod
    def from_dict(cls, d):
        return cls()


class Leg(Pos):
    @classmethod
    def build(cls, d):
        return Pos.from_dict(d)


def load(d):
    a = Pos.from_dict(d)
    b = Leg.from_dict(d)
    c = Other.from_dict(d)
    return a, b, c
`)
	result, err := NewPythonExtractor().Extract("m.py", src)
	require.NoError(t, err)

	byLine := map[int]string{}
	for _, ed := range result.Edges {
		if ed.Kind == graph.EdgeCalls && strings.HasSuffix(ed.To, ".from_dict") {
			byLine[ed.Line] = ed.To
		}
	}
	assert.Equal(t, map[int]string{
		10: "m.py::Pos.from_dict",
		14: "m.py::Pos.from_dict",
		15: "unresolved::*.from_dict",
		16: "unresolved::*.from_dict",
	}, byLine)
}

// TestPyReceiver_RebindingKeepsClassNamedCallsUntyped: once the file binds
// a class's name to anything else, the name may hold any object at a call,
// so `Pos.from_dict(...)` is not bound to this file's Pos.
func TestPyReceiver_RebindingKeepsClassNamedCallsUntyped(t *testing.T) {
	const class = "class Pos:\n    @classmethod\n    def from_dict(cls, d):\n        return cls()\n\n\n"
	for name, body := range map[string]string{
		"parameter":              "def f(Pos):\n    return Pos.from_dict({})\n",
		"default param":          "def f(Pos=None):\n    return Pos.from_dict({})\n",
		"star param":             "def f(*Pos):\n    return Pos.from_dict({})\n",
		"assignment":             "def f(other):\n    Pos = other\n    return Pos.from_dict({})\n",
		"tuple target":           "def f(pair):\n    a, Pos = pair\n    return Pos.from_dict({})\n",
		"for target":             "def f(xs):\n    for Pos in xs:\n        Pos.from_dict({})\n",
		"with target":            "def f(cm):\n    with cm as Pos:\n        Pos.from_dict({})\n",
		"except target":          "def f():\n    try:\n        pass\n    except Exception as Pos:\n        Pos.from_dict({})\n",
		"lambda param":           "f = lambda Pos: Pos.from_dict({})\n",
		"comprehension":          "def f(xs):\n    return [Pos.from_dict({}) for Pos in xs]\n",
		"walrus":                 "def f(g):\n    if (Pos := g()):\n        Pos.from_dict({})\n",
		"second class":           "class Pos:\n    def from_dict(self, d):\n        pass\n\n\ndef f():\n    return Pos.from_dict({})\n",
		"relative import":        "def f():\n    from .other import Pos\n    return Pos.from_dict({})\n",
		"import":                 "import Pos\n\n\ndef f():\n    return Pos.from_dict({})\n",
		"match capture":          "def f(v):\n    match v:\n        case [Pos]:\n            Pos.from_dict({})\n",
		"type parameter":         "def f[Pos](x):\n    return Pos.from_dict({})\n",
		"type alias":             "type Pos = int\n\n\ndef f():\n    return Pos.from_dict({})\n",
		"nested class":           "class Outer:\n    class Pos:\n        def from_dict(self, d):\n            pass\n\n\ndef f():\n    return Pos.from_dict({})\n",
		"no rebinding (control)": "def f(d: dict[str, Pos]) -> list[Pos]:\n    x: Pos = Pos.from_dict(d)\n    return [x]\n",
	} {
		t.Run(name, func(t *testing.T) {
			result, err := NewPythonExtractor().Extract("m.py", []byte(class+body))
			require.NoError(t, err)
			var got []string
			for _, ed := range result.Edges {
				if ed.Kind == graph.EdgeCalls && strings.Contains(ed.To, "from_dict") {
					got = append(got, ed.To)
				}
			}
			require.NotEmpty(t, got, "expected a from_dict call edge")
			for _, to := range got {
				if name == "no rebinding (control)" {
					assert.Equal(t, "m.py::Pos.from_dict", to)
				} else {
					assert.NotEqual(t, "m.py::Pos.from_dict", to)
				}
			}
		})
	}
}

func TestPyReceiver_AnnotatedParametersBind(t *testing.T) {
	src := []byte(`from typing import Optional


class Widget:
    pass


def draw(target: Widget, fallback: Optional[Widget], maybe: Widget | None, quoted: "Widget", n: int = 0):
    target.paint()
    fallback.paint()
    maybe.paint()
    quoted.paint()
`)
	e := NewPythonExtractor()
	result, err := e.Extract("draw.py", src)
	require.NoError(t, err)

	assert.Equal(t, "Widget", pyCallReceiverTypes(result.Edges)["unresolved::*.paint"],
		"annotated parameters, Optional[...], PEP 604 `| None` and quoted forward refs all name Widget")
}

func TestPyReceiver_ContainerAnnotationsAreNotBound(t *testing.T) {
	// The element type of a container is NOT the type of the variable —
	// binding `xs.append(...)` to Widget would attach the call to an
	// unrelated class.
	src := []byte(`class Widget:
    pass


def collect(xs: list[Widget], m: dict[str, Widget], cb: Callable[[Widget], None], both: Widget | Console):
    xs.append(1)
    m.update({})
    cb.call()
    both.paint()
`)
	e := NewPythonExtractor()
	result, err := e.Extract("collect.py", src)
	require.NoError(t, err)

	recv := pyCallReceiverTypes(result.Edges)
	for _, target := range []string{
		"unresolved::*.append", "unresolved::*.update",
		"unresolved::*.call", "unresolved::*.paint",
	} {
		assert.Empty(t, recv[target],
			"container elements and ambiguous unions must not be stamped as a receiver type (%s)", target)
	}
}

func TestPyReceiver_BindingsDoNotLeakAcrossFunctions(t *testing.T) {
	src := []byte(`class Console:
    pass


def owns_it():
    m = Console()
    m.render()


def borrows_the_name():
    m.render()
`)
	e := NewPythonExtractor()
	result, err := e.Extract("scope.py", src)
	require.NoError(t, err)

	var typed, untyped int
	for _, ed := range result.Edges {
		if ed.Kind != graph.EdgeCalls || ed.To != "unresolved::*.render" {
			continue
		}
		if ed.Meta != nil && ed.Meta["receiver_type"] == "Console" {
			typed++
		} else {
			untyped++
		}
	}
	assert.Equal(t, 1, typed, "only the function that assigned `m` gets the type")
	assert.Equal(t, 1, untyped, "another function's local must not type this call")
}

func TestPyReceiver_ModuleScopeIsVisibleInsideFunctions(t *testing.T) {
	src := []byte(`class Console:
    pass


console = Console()


def render_it():
    console.render()
`)
	e := NewPythonExtractor()
	result, err := e.Extract("modscope.py", src)
	require.NoError(t, err)

	assert.Equal(t, "Console", pyCallReceiverTypes(result.Edges)["unresolved::*.render"],
		"module-level bindings are globals and stay visible inside functions")
}

func TestPyReceiver_ConflictingAssignmentsYieldNoType(t *testing.T) {
	// A flow-insensitive environment cannot say which assignment reaches
	// the call, and a wrong receiver_type binds at a high-confidence tier.
	src := []byte(`class Console:
    pass


class Widget:
    pass


def ambiguous(flag):
    thing = Console()
    if flag:
        thing = Widget()
    thing.render()
`)
	e := NewPythonExtractor()
	result, err := e.Extract("conflict.py", src)
	require.NoError(t, err)

	assert.Empty(t, pyCallReceiverTypes(result.Edges)["unresolved::*.render"],
		"a name assigned two different classes in one scope must yield no receiver type")
}

func TestPyReceiver_AnnotationOutranksConstructorInference(t *testing.T) {
	src := []byte(`class Console:
    pass


class Widget:
    pass


def declared(thing: Widget):
    thing = Console()
    thing.render()
`)
	e := NewPythonExtractor()
	result, err := e.Extract("declared.py", src)
	require.NoError(t, err)

	assert.Equal(t, "Widget", pyCallReceiverTypes(result.Edges)["unresolved::*.render"],
		"a written annotation is a declaration and outranks an inferred constructor type")
}

func TestPyReceiverTypeFromAnnotation(t *testing.T) {
	cases := []struct{ in, want string }{
		{"Widget", "Widget"},
		{"models.Model", "Model"},
		{"Optional[Widget]", "Widget"},
		{"typing.Optional[Widget]", "Widget"},
		{"Union[Widget, None]", "Widget"},
		{"Widget | None", "Widget"},
		{"None | Widget", "Widget"},
		{"Annotated[Widget, Field(...)]", "Widget"},
		{"Final[Widget]", "Widget"},
		{`"Widget"`, "Widget"},
		{"'Widget'", "Widget"},
		{"Repo[User]", "Repo"},
		// Nested `|` inside brackets is not a top-level union — this shape
		// once recursed until the stack overflowed.
		{"Optional[int | str]", ""},
		{"Widget | Console", ""},
		{"list[Widget]", ""},
		{"dict[str, Widget]", ""},
		{"Sequence[Widget]", ""},
		{"Callable[[Widget], None]", ""},
		{"Type[Widget]", ""},
		{"int", ""},
		{"str", ""},
		{"Any", ""},
		{"None", ""},
		{"object", ""},
		{"self", ""},
		{"", ""},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, pyReceiverTypeFromAnnotation(c.in), "annotation %q", c.in)
	}
}

func TestPyReceiver_VariadicParamsAreNotBound(t *testing.T) {
	// `*args: Widget` makes args a TUPLE of Widget, not a Widget.
	src := []byte(`class Widget:
    pass


def spread(*args: Widget, **kwargs: Widget):
    args.count(1)
    kwargs.get("x")
`)
	e := NewPythonExtractor()
	result, err := e.Extract("variadic.py", src)
	require.NoError(t, err)

	recv := pyCallReceiverTypes(result.Edges)
	assert.Empty(t, recv["unresolved::*.count"])
	assert.Empty(t, recv["unresolved::*.get"])
}

func TestPyReceiver_SelfReceiverIsMarked(t *testing.T) {
	// receiver_self separates the caller's own class from a type name read
	// from an annotation, which may have been written qualified.
	src := []byte(`from . import beta


class State(beta.State):
    def helper(self):
        return 2

    def own(self):
        return self.helper()

    @classmethod
    def build(cls):
        return cls.make()

    def merge(self, other: beta.State):
        return other.combine()
`)
	result, err := NewPythonExtractor().Extract("svc/zeta.py", src)
	require.NoError(t, err)

	marked := map[string]bool{}
	for _, ed := range result.Edges {
		if ed.Kind != graph.EdgeCalls || ed.Meta == nil {
			continue
		}
		if self, _ := ed.Meta["receiver_self"].(bool); self {
			marked[ed.To] = true
		}
	}
	assert.True(t, marked["unresolved::*.helper"], "self.helper() is marked")
	assert.True(t, marked["unresolved::*.make"], "cls.make() is marked")
	assert.False(t, marked["unresolved::*.combine"], "a call on an annotated parameter is not marked")
}
