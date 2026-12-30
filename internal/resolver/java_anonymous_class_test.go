package resolver

import (
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

func TestJavaAnonymousClass_OverridesAndOuterMembers(t *testing.T) {
	const src = `public abstract class TypeAdapter<T> {
  public abstract void write(JsonWriter out, T value);

  public final TypeAdapter<T> nullSafe() {
    return new TypeAdapter<T>() {
      @Override public void write(JsonWriter out, T value) {}
      @Override public T read(JsonReader reader) { return null; }
    };
  }

  public abstract T read(JsonReader in);
}
`
	res, err := languages.NewJavaExtractor().Extract("TypeAdapter.java", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	g := graph.New()
	for _, n := range res.Nodes {
		g.AddNode(n)
	}
	for _, e := range res.Edges {
		g.AddEdge(e)
	}

	r := New(g)
	r.ResolveAll()
	r.InferOverrides()

	wantOverrides := map[string]string{
		"TypeAdapter.java::TypeAdapter$anon@5.write": "TypeAdapter.java::TypeAdapter.write",
		"TypeAdapter.java::TypeAdapter$anon@5.read":  "TypeAdapter.java::TypeAdapter.read",
	}
	for from, wantTo := range wantOverrides {
		var found bool
		for _, e := range g.GetOutEdges(from) {
			if e.Kind == graph.EdgeOverrides && e.To == wantTo {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing EdgeOverrides %s -> %s (out=%v)", from, wantTo, g.GetOutEdges(from))
		}
	}
}

func TestJavaAnonymousClass_BareCallResolvesToOuterClass(t *testing.T) {
	const hostSrc = `package app;

class Base {
  void shared() {}
}

class Host {
  void helper() {}
  void shared() {}

  Base make() {
    return new Base() {
      void run() {
        helper();
        shared();
      }
    };
  }
}
`
	const otherSrc = `package app;

class Other {
  void helper() {}
  void shared() {}
}
`
	ext := languages.NewJavaExtractor()
	g := graph.New()
	for file, src := range map[string]string{"app/Host.java": hostSrc, "app/Other.java": otherSrc} {
		res, err := ext.Extract(file, []byte(src))
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range res.Nodes {
			g.AddNode(n)
		}
		for _, e := range res.Edges {
			g.AddEdge(e)
		}
	}

	r := New(g)
	r.ResolveAll()

	callerID := "app/Host.java::Base$anon@12.run"
	calls := map[string]bool{}
	for _, e := range g.GetOutEdges(callerID) {
		if e.Kind == graph.EdgeCalls {
			calls[e.To] = true
		}
	}
	if !calls["app/Host.java::Host.helper"] {
		t.Errorf("expected bare helper() in anonymous class to resolve to app/Host.java::Host.helper, got %v", calls)
	}
	if !calls["app/Host.java::Base.shared"] {
		t.Errorf("expected bare shared() in anonymous class to resolve to superclass app/Host.java::Base.shared, got %v", calls)
	}
}
