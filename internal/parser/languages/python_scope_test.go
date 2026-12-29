package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

// pyCallTargets returns the target of the call on each line, for sources with
// one call per line.
func pyCallTargets(t *testing.T, src string) map[int]string {
	t.Helper()
	result, err := NewPythonExtractor().Extract("m.py", []byte(src))
	require.NoError(t, err)
	out := map[int]string{}
	for _, e := range result.Edges {
		if e.Kind == graph.EdgeCalls {
			out[e.Line] = e.To
		}
	}
	return out
}

// An import inside a function says nothing about the rest of the file (#2971).
func TestPyScope_FunctionImportStaysInItsFunction(t *testing.T) {
	got := pyCallTargets(t, `def test_one():
    from blueprintapp import app
    app.test_client()
    def inner():
        app.inner_call()
    return lambda: app.lambda_call()


def test_two(app):
    app.test_request_context()


def test_three():
    app()
`)
	assert.Equal(t, map[int]string{
		3:  "unresolved::extern::blueprintapp.app::test_client",
		5:  "unresolved::extern::blueprintapp.app::inner_call",
		6:  "unresolved::extern::blueprintapp.app::lambda_call",
		10: "unresolved::*.test_request_context",
		14: "unresolved::app",
	}, got)
}

func TestPyScope_LocalNamesHideAnImport(t *testing.T) {
	const imp = "from pkg import app, other\n"
	for name, src := range map[string]string{
		"parameter":              "def f(app):\n    app.m()\n",
		"typed parameter":        "def f(app: App):\n    app.m()\n",
		"default parameter":      "def f(app=None):\n    app.m()\n",
		"keyword-only parameter": "def f(*, app):\n    app.m()\n",
		"variadic parameter":     "def f(*app):\n    app.m()\n",
		"variable":               "def f():\n    app = 1 + 1\n    app.m()\n",
		"unpacking":              "def f(p):\n    app, b = p\n    app.m()\n",
		"loop":                   "def f(xs):\n    for app in xs:\n        app.m()\n",
		"with":                   "def f(x):\n    with x as app:\n        app.m()\n",
		"except":                 "def f(x):\n    try:\n        pass\n    except E as app:\n        app.m()\n",
		"walrus":                 "def f(x):\n    if (app := x):\n        app.m()\n",
		"match capture":          "def f(x):\n    match x:\n        case [app]:\n            app.m()\n",
		"lambda parameter":       "f = lambda app: app.m()\n",
		"comprehension":          "def f(xs):\n    return [app.m() for app in xs]\n",
		"enclosing parameter":    "def f(app):\n    def g():\n        app.m()\n",
		"relative import":        "def f():\n    from . import app\n    app.m()\n",
	} {
		t.Run(name, func(t *testing.T) {
			var targets []string
			for _, to := range pyCallTargets(t, imp+src) {
				targets = append(targets, to)
			}
			assert.Equal(t, []string{"unresolved::*.m"}, targets)
		})
	}
}

func TestPyScope_ImportStillReachesItsCalls(t *testing.T) {
	const imp = "from pkg import app\n"
	const want = "unresolved::extern::pkg.app::m"
	for name, src := range map[string]string{
		"module level":              imp + "app.m()\n",
		"function":                  imp + "def f():\n    app.m()\n",
		"import below the function": "def f():\n    app.m()\n" + imp,
		"method":                    imp + "class C:\n    def f(self):\n        app.m()\n",
		"class attribute":           imp + "class C:\n    app = None\n    def f(self):\n        app.m()\n",
		"guarded import":            "try:\n    " + imp + "except ImportError:\n    app = None\n\ndef f():\n    app.m()\n",
		"import in a method":        "class C:\n    def f(self):\n        " + imp + "        app.m()\n",
		"import over a parameter":   "def f(app=None):\n    if app is None:\n        " + imp + "    app.m()\n",
		"default value":             imp + "def f(app=app.m()):\n    pass\n",
		"first iterable":            imp + "def f():\n    return [app for app in app.m()]\n",
		"class pattern":             imp + "def f(x):\n    match x:\n        case app():\n            app.m()\n",
		"keyword argument":          imp + "def f(g):\n    return dict(app=1) and app.m()\n",
		"global import":             "def g():\n    global app\n    " + imp + "\ndef f():\n    app.m()\n",
	} {
		t.Run(name, func(t *testing.T) {
			var targets []string
			for _, to := range pyCallTargets(t, src) {
				targets = append(targets, to)
			}
			assert.Contains(t, targets, want)
		})
	}
}

// `import a.b` binds `a`, the package. A receiver belongs to the longest
// module the file imports (#3183).
func TestPyScope_DottedImportBindsThePackage(t *testing.T) {
	for _, c := range []struct{ name, src, want string }{
		{"package", "import os.path\nos.getcwd()\n", "os::getcwd"},
		{"module", "import os.path\nos.path.join()\n", "os.path::join"},
		{"package of a deep import", "import xml.dom.minidom\nxml.foo()\n", "xml::foo"},
		{"parent of a deep import", "import xml.dom.minidom\nxml.dom.foo()\n", "xml.dom::foo"},
		{"deep import", "import xml.dom.minidom\nxml.dom.minidom.parse()\n", "xml.dom.minidom::parse"},
		{"attribute of a module", "import os.path\nos.path.sep.join()\n", "os.path::join"},
		{"attribute of the package", "import os.path\nos.environ.get()\n", "os::get"},
		{"longer name", "import os.path\nos.pathology.m()\n", "os::m"},
		{"two modules", "import a.b\nimport a.c\na.b.m()\n", "a.b::m"},
		{"two modules, the other", "import a.b\nimport a.c\na.c.m()\n", "a.c::m"},
		{"package after the module", "import a.b\nimport a\na.b.m()\n", "a.b::m"},
		{"two modules in one statement", "import a.b, c.d\nc.d.m()\n", "c.d::m"},
		{"two modules in one statement, the first", "import a.b, c.d\na.b.m()\n", "a.b::m"},
		{"module beside an alias", "import a.b, c.d as x\na.b.m()\n", "a.b::m"},
		{"alias beside a module", "import a.b, c.d as x\nx.m()\n", "c.d::m"},
		{"name from a dotted module", "from a.b import c\nc.m()\n", "a.b.c::m"},
		{"import in a function", "import a.b\ndef f():\n    import a.c\n    a.b.m()\n", "a.b::m"},
		{"alias", "import a.b as x\nx.m()\n", "a.b::m"},
		{"alias over the package", "import a.b\nimport c.d as a\na.b.m()\n", "c.d::m"},
		{"name from another module", "import a.b\nfrom c import a\na.b.m()\n", "c.a::m"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var targets []string
			for _, to := range pyCallTargets(t, c.src) {
				targets = append(targets, to)
			}
			assert.Equal(t, []string{"unresolved::extern::" + c.want}, targets)
		})
	}
}

func TestPyScope_AliasedModuleUnderBoundPackage(t *testing.T) {
	got := pyCallTargets(t, `import xml.dom.minidom
import xml.dom.pulldom as pd
xml.dom.pulldom.parse("file")
pd.parse("file")
`)
	const target = "unresolved::extern::xml.dom.pulldom::parse"
	assert.Equal(t, map[int]string{3: target, 4: target}, got)

	// Importing only the alias does not bind xml.
	got = pyCallTargets(t, `import xml.dom.pulldom as pd
xml.dom.pulldom.parse("file")
`)
	assert.Equal(t, map[int]string{2: "unresolved::*.parse"}, got)
}

// A name in one function says nothing about a class of the module in another.
func TestPyScope_ClassOfTheFileIsNamedPerScope(t *testing.T) {
	got := pyCallTargets(t, `class Pos:
    def parse(d):
        pass


def takes_another(Pos):
    Pos.parse(1)


def imports_another():
    from other import Pos
    Pos.parse(1)


def uses_the_class():
    Pos.parse(1)
`)
	assert.Equal(t, map[int]string{
		7:  "unresolved::*.parse",
		12: "unresolved::extern::other.Pos::parse",
		16: "m.py::Pos.parse",
	}, got)
}

// A bare decorator is a call to what its name means in the decorator's scope.
func TestPyScope_BareDecorator(t *testing.T) {
	got := pyCallTargets(t, `def tag(f):
    return f


def local_import():
    from deco import mark
    @mark
    def a():
        pass


def not_imported_here():
    @mark
    def b():
        pass


def parameter(tag):
    @tag
    def c():
        pass


@tag
def d():
    pass
`)
	assert.Equal(t, map[int]string{
		7:  "unresolved::extern::deco.mark::mark",
		24: "unresolved::tag",
	}, got)
}

// Trailing dotted attribute segments after the matched import prefix go into
// Meta["py_attr_path"] while keeping the edge target unchanged, so the resolver
// can resolve submodule calls (`flask.json.dumps`) without misclassifying
// `datetime.datetime.now()` or binding `pkg.Cls.method()` to `Cls`.
func TestPyScope_AttrPathMetadata(t *testing.T) {
	cases := []struct {
		name     string
		src      string
		wantTo   string
		wantAttr string
	}{
		{"submodule on import", "import flask\nflask.json.dumps(x)\n", "unresolved::extern::flask::dumps", "json"},
		{"submodule on aliased import", "import flask as f\nf.json.dumps(x)\n", "unresolved::extern::flask::dumps", "json"},
		{"nested submodule", "import flask\nflask.json.provider.dumps(x)\n", "unresolved::extern::flask::dumps", "json.provider"},
		{"attribute after dotted import", "import os.path\nos.path.sep.join(xs)\n", "unresolved::extern::os.path::join", "sep"},
		{"exact dotted import has no attr path", "import os.path\nos.path.join(a, b)\n", "unresolved::extern::os.path::join", ""},
		{"class method through module", "import pkg\npkg.Cls.method()\n", "unresolved::extern::pkg::method", "Cls"},
		{"class method through from-imported module", "from app import models\nmodels.User.create()\n", "unresolved::extern::app.models::create", "User"},
		{"stdlib class chain", "import datetime\ndatetime.datetime.now()\n", "unresolved::extern::datetime::now", "datetime"},
		{"call expression in chain skipped", "import flask\nflask.get_app().run()\n", "unresolved::extern::flask::run", ""},
	}
	e := NewPythonExtractor()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res, err := e.Extract("m.py", []byte(c.src))
			require.NoError(t, err)
			var matched *graph.Edge
			for _, edge := range res.Edges {
				if edge.Kind == graph.EdgeCalls && edge.To == c.wantTo {
					matched = edge
					break
				}
			}
			require.NotNil(t, matched, "expected edge %s in %v", c.wantTo, res.Edges)
			gotAttr, _ := matched.Meta["py_attr_path"].(string)
			assert.Equal(t, c.wantAttr, gotAttr)
		})
	}
}
