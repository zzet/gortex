package tstypes

import (
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

const pySvc = `class Svc:
    def run(self):
        pass

    def stop(self):
        pass
`

func TestPython_AnnotatedParamResolvesCall(t *testing.T) {
	g, dir := buildFixture(t, map[string]string{
		"app/svc.py": pySvc,
		"app/main.py": `from app.svc import Svc


def handle(s: Svc):
    s.run()
`,
	})
	p := NewProvider(PythonSpec(), zap.NewNop())
	if _, err := p.Enrich(g, dir); err != nil {
		t.Fatal(err)
	}
	caller := nodeByNameKind(t, g, "handle", graph.KindFunction)
	target := nodeByNameKind(t, g, "run", graph.KindMethod)
	e := callEdgeTo(g, caller.ID, target.ID)
	if e == nil {
		t.Fatalf("annotated-param call not resolved; edges: %v", g.GetOutEdges(caller.ID))
	}
	assertASTProvenance(t, e, "python-types")
}

// `s = Svc()` is convention-based constructor inference — it must only
// fire because Svc resolves to a real class node.
func TestPython_ConstructorInferenceResolvesCall(t *testing.T) {
	g, dir := buildFixture(t, map[string]string{
		"app/svc.py": pySvc,
		"app/main.py": `from app.svc import Svc


def main():
    s = Svc()
    s.run()
`,
	})
	p := NewProvider(PythonSpec(), zap.NewNop())
	if _, err := p.Enrich(g, dir); err != nil {
		t.Fatal(err)
	}
	caller := nodeByNameKind(t, g, "main", graph.KindFunction)
	target := nodeByNameKind(t, g, "run", graph.KindMethod)
	if callEdgeTo(g, caller.ID, target.ID) == nil {
		t.Fatalf("constructor-inferred call not resolved; edges: %v", g.GetOutEdges(caller.ID))
	}
}

// A capitalized factory that is NOT a class must not ground a receiver.
func TestPython_CapitalizedFactoryDoesNotGround(t *testing.T) {
	g, dir := buildFixture(t, map[string]string{
		"app/util.py": `def Build():
    return object()
`,
		"app/main.py": `from app.util import Build


def main():
    s = Build()
    s.run()
`,
	})
	p := NewProvider(PythonSpec(), zap.NewNop())
	if _, err := p.Enrich(g, dir); err != nil {
		t.Fatal(err)
	}
	caller := nodeByNameKind(t, g, "main", graph.KindFunction)
	assertUntouched(t, g, caller.ID, "run", "python-types")
}

func TestPython_ImportHintDisambiguates(t *testing.T) {
	g, dir := buildFixture(t, map[string]string{
		"app/svc.py":   pySvc,
		"other/svc.py": pySvc,
		"app/main.py": `from app.svc import Svc


def main():
    s = Svc()
    s.run()
`,
	})
	p := NewProvider(PythonSpec(), zap.NewNop())
	if _, err := p.Enrich(g, dir); err != nil {
		t.Fatal(err)
	}
	caller := nodeByNameKind(t, g, "main", graph.KindFunction)
	want := "app/svc.py::Svc.run"
	if callEdgeTo(g, caller.ID, want) == nil {
		t.Fatalf("import-hinted call did not land on %s; edges: %v", want, g.GetOutEdges(caller.ID))
	}
	if callEdgeTo(g, caller.ID, "other/svc.py::Svc.run") != nil {
		t.Fatal("call landed on the wrong module's class")
	}
}

func TestPython_BaseClassExtendsSynthesis(t *testing.T) {
	g, dir := buildFixture(t, map[string]string{
		"app/svc.py": pySvc,
		"app/sub.py": `from app.svc import Svc


class Sub(Svc):
    def extra(self):
        pass
`,
	})
	p := NewProvider(PythonSpec(), zap.NewNop())
	if _, err := p.Enrich(g, dir); err != nil {
		t.Fatal(err)
	}
	sub := nodeByNameKind(t, g, "Sub", graph.KindType)
	svc := nodeByNameKind(t, g, "Svc", graph.KindType)
	e := edgeBetween(g, sub.ID, graph.EdgeExtends, svc.ID)
	if e == nil {
		t.Fatalf("extends edge missing; edges: %v", g.GetOutEdges(sub.ID))
	}
	assertASTProvenance(t, e, "python-types")
}

// self-qualified calls and `self.x = Svc()` fields resolve in-class.
func TestPython_SelfAndFieldReceivers(t *testing.T) {
	g, dir := buildFixture(t, map[string]string{
		"app/svc.py": pySvc,
		"app/app.py": `from app.svc import Svc


class App:
    def __init__(self):
        self.worker = Svc()

    def direct(self):
        self.helper()

    def helper(self):
        self.worker.run()
`,
	})
	p := NewProvider(PythonSpec(), zap.NewNop())
	if _, err := p.Enrich(g, dir); err != nil {
		t.Fatal(err)
	}
	direct := nodeByNameKind(t, g, "direct", graph.KindMethod)
	helper := nodeByNameKind(t, g, "helper", graph.KindMethod)
	if callEdgeTo(g, direct.ID, helper.ID) == nil {
		t.Fatalf("self.helper() not resolved; edges: %v", g.GetOutEdges(direct.ID))
	}
	run := nodeByNameKind(t, g, "run", graph.KindMethod)
	if callEdgeTo(g, helper.ID, run.ID) == nil {
		t.Fatalf("self.worker.run() not resolved; edges: %v", g.GetOutEdges(helper.ID))
	}
}

func TestPython_AmbiguousReceiverStaysUntouched(t *testing.T) {
	g, dir := buildFixture(t, map[string]string{
		"app/svc.py": pySvc,
		"app/alt.py": `class Alt:
    def run(self):
        pass
`,
		"app/main.py": `from app.alt import Alt
from app.svc import Svc


def main():
    s = Svc()
    s = Alt()
    s.run()
`,
	})
	p := NewProvider(PythonSpec(), zap.NewNop())
	if _, err := p.Enrich(g, dir); err != nil {
		t.Fatal(err)
	}
	caller := nodeByNameKind(t, g, "main", graph.KindFunction)
	assertUntouched(t, g, caller.ID, "run", "python-types")
}

// A name behind an imported module never means the class of that name in the
// file itself.
func TestPython_QualifiedBaseIsNotTheClassOfTheFile(t *testing.T) {
	const own = "\n\nclass Model:\n    pass\n\n\n"
	files := map[string]string{
		"pkg/__init__.py":        "",
		"pkg/models/__init__.py": "from .base import Model\n",
		"pkg/models/base.py":     "class Model:\n    pass\n",
		"pkg/forms.py":           "class Model:\n    pass\n",
		"other/base.py":          "class Model:\n    pass\n",
	}
	cases := map[string]struct{ source, want string }{
		"from":            {"from pkg import models" + own + "class Child(models.Model):\n    pass\n", "pkg/models/base.py"},
		"from_as":         {"from pkg import forms as m" + own + "class Child(m.Model):\n    pass\n", "pkg/forms.py"},
		"import_as":       {"import pkg.forms as m" + own + "class Child(m.Model):\n    pass\n", "pkg/forms.py"},
		"import_dotted":   {"import pkg.forms" + own + "class Child(pkg.forms.Model):\n    pass\n", "pkg/forms.py"},
		"relative":        {"from . import models" + own + "class Child(models.Model):\n    pass\n", "pkg/models/base.py"},
		"relative_parent": {"from ..pkg import forms" + own + "class Child(forms.Model):\n    pass\n", "pkg/forms.py"},
		"not_indexed":     {"import peewee" + own + "class Child(peewee.Model):\n    pass\n", ""},
		"two_in_package":  {"import pkg" + own + "class Child(pkg.Model):\n    pass\n", ""},
		"nested":          {"import pkg\n\n\nclass Outer:\n    class Model:\n        pass\n\n\nclass Child(Outer.Model):\n    pass\n", "pkg/nested.py"},
		"not_a_module":    {"import pkg" + own + "def make(self):\n    class Child(self.Model):\n        pass\n", "pkg/not_a_module.py"},
	}
	for name, c := range cases {
		files["pkg/"+name+".py"] = c.source
	}
	g, dir := buildFixture(t, files)
	if _, err := NewProvider(PythonSpec(), zap.NewNop()).Enrich(g, dir); err != nil {
		t.Fatal(err)
	}
	for name, c := range cases {
		var got []string
		for _, e := range g.GetOutEdges("pkg/" + name + ".py::Child") {
			if e.Kind == graph.EdgeExtends && !graph.IsUnresolvedTarget(e.To) {
				got = append(got, e.To)
			}
		}
		if want := c.want + "::Model"; c.want == "" && got != nil || c.want != "" && (len(got) != 1 || got[0] != want) {
			t.Errorf("%s: extends %v, want %q", name, got, c.want)
		}
	}
}
