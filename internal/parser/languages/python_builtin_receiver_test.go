package languages

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

// pyBuiltinReceivers maps the method name of every attribute call to the
// built-in type its receiver is known to have, "" for a call without one.
func pyBuiltinReceivers(t *testing.T, src string) map[string]string {
	t.Helper()
	result, err := NewPythonExtractor().Extract("m.py", []byte(src))
	require.NoError(t, err)
	out := map[string]string{}
	for _, e := range result.Edges {
		if name, ok := strings.CutPrefix(e.To, "unresolved::*."); ok && e.Kind == graph.EdgeCalls {
			builtin, _ := e.Meta["receiver_builtin"].(string)
			out[name] = builtin
		}
	}
	return out
}

func TestPyReceiver_DeclaredBuiltinsAreStamped(t *testing.T) {
	got := pyBuiltinReceivers(t, `import typing as t
from typing import Dict, Optional


def f(
    a: dict, b: dict[str, t.Any], c: t.Dict[str, int], d: Dict[str, int],
    e: Optional[dict[str, int]], g: list[int] | None, h: "dict[str, int]", i: str = "",
):
    a.ma()
    b.mb()
    c.mc()
    d.md()
    e.me()
    g.mg()
    h.mh()
    i.mi()


def local():
    x: dict[str, int] = load()
    y: set = load()
    x.mx()
    y.my()
`)
	assert.Equal(t, map[string]string{
		"ma": "dict", "mb": "dict", "mc": "dict", "md": "dict", "me": "dict",
		"mg": "list", "mh": "dict", "mi": "str", "mx": "dict", "my": "set",
	}, got)
}

func TestPyReceiver_BuiltinValuesAreStamped(t *testing.T) {
	got := pyBuiltinReceivers(t, `def f():
    a = {}
    b = {"k": 1}
    c = []
    d = [v for v in range(3)]
    e = {1, 2}
    g = "text"
    h = dict(k=1)
    i = {k: 1 for k in c}
    a.ma()
    b.mb()
    c.mc()
    d.md()
    e.me()
    g.mg()
    h.mh()
    i.mi()
`)
	assert.Equal(t, map[string]string{
		"ma": "dict", "mb": "dict", "mc": "list", "md": "list",
		"me": "set", "mg": "str", "mh": "dict", "mi": "dict",
	}, got)
}

// Anything short of a plain built-in keeps the call as it was: the stamp
// takes the project's methods away from it.
func TestPyReceiver_UnclearReceiversAreNotStamped(t *testing.T) {
	for name, src := range map[string]string{
		"no annotation":            "def f(o):\n    o.m()\n",
		"class":                    "def f(o: Scaffold):\n    o.m()\n",
		"union with a class":       "def f(o: dict | Scaffold):\n    o.m()\n",
		"mapping protocol":         "from typing import Mapping\ndef f(o: Mapping[str, int]):\n    o.m()\n",
		"capitalised own class":    "from .types import Dict\ndef f(o: Dict):\n    o.m()\n",
		"attribute of the name":    "def f(o: dict):\n    o.x.m()\n",
		"reassigned by a call":     "def f():\n    o = {}\n    o = load()\n    o.m()\n",
		"reassigned in a loop":     "def f(xs):\n    o = {}\n    for o in xs:\n        o.m()\n",
		"reassigned by with":       "def f():\n    o = None\n    o = {}\n    with load() as o:\n        o.m()\n",
		"reassigned by unpacking":  "def f():\n    o = {}\n    o, p = load()\n    o.m()\n",
		"reassigned by a walrus":   "def f():\n    o = {}\n    if (o := load()):\n        o.m()\n",
		"parameter with a default": "def f(o=None):\n    if o is None:\n        o = {}\n    o.m()\n",
		"other function's local":   "def g():\n    o = {}\n\ndef f(o):\n    o.m()\n",
		"module value, own param":  "o = {}\n\ndef f(o):\n    o.m()\n",
		"module value, global":     "o = {}\n\ndef g():\n    global o\n    o = load()\n\ndef f():\n    o.m()\n",
		"class of that name":       "class dict:\n    pass\n\ndef f(o: dict):\n    o.m()\n",
		"lambda parameter":         "def f():\n    o = {}\n    return lambda o: o.m()\n",
		"comprehension variable":   "def f(xs):\n    o = {}\n    return [o.m() for o in xs]\n",
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, map[string]string{"m": ""}, onlyKey(pyBuiltinReceivers(t, src), "m"))
		})
	}
}

// The receiver itself can be a literal, and *args and **kwargs always are a
// tuple and a dict.
func TestPyReceiver_LiteralsAndVariadicsAreStamped(t *testing.T) {
	assert.Equal(t, map[string]string{"join": "str", "get": "dict", "index": "tuple"},
		pyBuiltinReceivers(t, "def f(*args: int, **kwargs: int):\n    \", \".join(args)\n    kwargs.get(\"k\")\n    args.index(1)\n"))
}

func onlyKey(m map[string]string, key string) map[string]string {
	v, ok := m[key]
	if !ok {
		return nil
	}
	return map[string]string{key: v}
}

func TestPyReceiver_ModuleLevelBuiltinIsStamped(t *testing.T) {
	assert.Equal(t, map[string]string{"m": "dict"}, pyBuiltinReceivers(t, "REGISTRY = {}\n\ndef f():\n    REGISTRY.m()\n"))
}
