package languages

import (
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// anonType returns the single anonymous synthetic type node and its outgoing
// EdgeExtends target, or fails the test if either is missing.
func anonTypeAndExtends(t *testing.T, res *parser.ExtractionResult) (*graph.Node, string) {
	t.Helper()
	var anon *graph.Node
	for _, n := range res.Nodes {
		if n.Kind == graph.KindType && n.Meta != nil {
			if v, _ := n.Meta["anonymous"].(bool); v {
				if anon != nil {
					t.Fatalf("expected exactly one anonymous type, found a second: %s", n.ID)
				}
				anon = n
			}
		}
	}
	if anon == nil {
		t.Fatal("no anonymous synthetic type node was extracted")
	}
	var extendsTo string
	for _, e := range res.Edges {
		if e.From == anon.ID && e.Kind == graph.EdgeExtends {
			extendsTo = e.To
		}
	}
	if extendsTo == "" {
		t.Fatalf("anonymous type %s has no EdgeExtends", anon.ID)
	}
	return anon, extendsTo
}

func TestJavaExtractor_AnonymousClass(t *testing.T) {
	const src = `package com.app;

class Host {
    void wire() {
        Runnable r = new Runnable() {
            public void run() {
                System.out.println("tick");
            }
        };
        r.run();
    }
}
`
	res, err := NewJavaExtractor().Extract("Host.java", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	anon, extendsTo := anonTypeAndExtends(t, res)
	if anon.Language != "java" {
		t.Errorf("anonymous type language = %q, want java", anon.Language)
	}
	if want := "unresolved::Runnable"; extendsTo != want {
		t.Errorf("anonymous class extends %q, want %q", extendsTo, want)
	}
	if sp, _ := anon.Meta["scope_parent"].(string); sp != "Runnable" {
		t.Errorf("scope_parent = %q, want Runnable", sp)
	}
}

func TestJavaExtractor_AnonymousClassInMethod(t *testing.T) {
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
	res, err := NewJavaExtractor().Extract("TypeAdapter.java", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	anon, extendsTo := anonTypeAndExtends(t, res)
	if anon.ID != "TypeAdapter.java::TypeAdapter$anon@5" {
		t.Fatalf("anon.ID = %q, want TypeAdapter.java::TypeAdapter$anon@5", anon.ID)
	}
	if extendsTo != "unresolved::TypeAdapter" {
		t.Errorf("extends = %q, want unresolved::TypeAdapter", extendsTo)
	}
	if outer, _ := anon.Meta["scope_outer"].(string); outer != "TypeAdapter" {
		t.Errorf("scope_outer = %q, want TypeAdapter", outer)
	}

	nodesByID := map[string]*graph.Node{}
	for _, n := range res.Nodes {
		nodesByID[n.ID] = n
	}
	membersOf := map[string][]string{}
	for _, e := range res.Edges {
		if e.Kind == graph.EdgeMemberOf {
			if n := nodesByID[e.From]; n != nil && n.Kind == graph.KindMethod {
				membersOf[e.To] = append(membersOf[e.To], e.From)
			}
		}
	}
	wantOuter := map[string]bool{
		"TypeAdapter.java::TypeAdapter.write":    true,
		"TypeAdapter.java::TypeAdapter.nullSafe": true,
		"TypeAdapter.java::TypeAdapter.read":     true,
	}
	if len(membersOf["TypeAdapter.java::TypeAdapter"]) != len(wantOuter) {
		t.Errorf("TypeAdapter members = %v, want %v", membersOf["TypeAdapter.java::TypeAdapter"], wantOuter)
	}
	for _, id := range membersOf["TypeAdapter.java::TypeAdapter"] {
		if !wantOuter[id] {
			t.Errorf("unexpected TypeAdapter member %q", id)
		}
	}

	wantAnon := map[string]bool{
		"TypeAdapter.java::TypeAdapter$anon@5.write": true,
		"TypeAdapter.java::TypeAdapter$anon@5.read":  true,
	}
	if len(membersOf[anon.ID]) != len(wantAnon) {
		t.Errorf("anon members = %v, want %v", membersOf[anon.ID], wantAnon)
	}
	for _, id := range membersOf[anon.ID] {
		if !wantAnon[id] {
			t.Errorf("unexpected anon member %q", id)
		}
	}
}

func TestJavaExtractor_AnonymousClassInField(t *testing.T) {
	const src = `class Host {
  private final Runnable task = new Runnable() {
    private int count;
    @Override public void run() {}
  };
  void run() {}
}
`
	res, err := NewJavaExtractor().Extract("Host.java", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	anon, extendsTo := anonTypeAndExtends(t, res)
	if extendsTo != "unresolved::Runnable" {
		t.Errorf("extends = %q, want unresolved::Runnable", extendsTo)
	}
	if outer, _ := anon.Meta["scope_outer"].(string); outer != "Host" {
		t.Errorf("scope_outer = %q, want Host", outer)
	}

	memberOf := map[string]string{}
	for _, e := range res.Edges {
		if e.Kind == graph.EdgeMemberOf {
			memberOf[e.From] = e.To
		}
	}
	if got := memberOf["Host.java::Runnable$anon@2.run"]; got != anon.ID {
		t.Errorf("anon run member_of = %q, want %q", got, anon.ID)
	}
	if got := memberOf["Host.java::Runnable$anon@2.count"]; got != anon.ID {
		t.Errorf("anon count member_of = %q, want %q", got, anon.ID)
	}
	if got := memberOf["Host.java::Host.run"]; got != "Host.java::Host" {
		t.Errorf("Host.run member_of = %q, want Host.java::Host", got)
	}
	if _, leaked := memberOf["Host.java::Host.count"]; leaked {
		t.Errorf("anonymous class field count leaked onto Host")
	}
}

func TestJavaExtractor_NestedClassInClass(t *testing.T) {
	const src = `class Outer {
  void outerMethod() {}
  class Inner {
    void innerMethod() {
      Runnable r = new Runnable() {
        public void run() {}
      };
    }
  }
}
`
	res, err := NewJavaExtractor().Extract("Outer.java", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	anon, _ := anonTypeAndExtends(t, res)
	if outer, _ := anon.Meta["scope_outer"].(string); outer != "Inner" {
		t.Errorf("anon scope_outer = %q, want Inner", outer)
	}
	var innerNode *graph.Node
	for _, n := range res.Nodes {
		if n.ID == "Outer.java::Inner" {
			innerNode = n
		}
	}
	if innerNode == nil {
		t.Fatal("missing Outer.java::Inner node")
	}
	if outer, _ := innerNode.Meta["scope_outer"].(string); outer != "Outer" {
		t.Errorf("Inner scope_outer = %q, want Outer", outer)
	}

	memberOf := map[string]string{}
	for _, e := range res.Edges {
		if e.Kind == graph.EdgeMemberOf {
			memberOf[e.From] = e.To
		}
	}
	if got := memberOf["Outer.java::Outer.outerMethod"]; got != "Outer.java::Outer" {
		t.Errorf("outerMethod member_of = %q, want Outer.java::Outer", got)
	}
	if got := memberOf["Outer.java::Inner.innerMethod"]; got != "Outer.java::Inner" {
		t.Errorf("innerMethod member_of = %q, want Outer.java::Inner", got)
	}
	if got := memberOf["Outer.java::Runnable$anon@5.run"]; got != anon.ID {
		t.Errorf("anon run member_of = %q, want %q", got, anon.ID)
	}
}

func TestJavaExtractor_AnonymousClassUninferableBaseFallsBackToOuter(t *testing.T) {
	const src = `class Host {
  void make() {
    Object a = new _helper() {
      private int count;
      void run() {}
    };
    Object b = new lowercaseBase() {
      private int flag;
      void execute() {}
    };
  }
}
`
	res, err := NewJavaExtractor().Extract("Host.java", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	memberOf := map[string]string{}
	for _, e := range res.Edges {
		if e.Kind == graph.EdgeMemberOf {
			memberOf[e.From] = e.To
		}
	}
	for _, wantMember := range []string{
		"Host.java::Host.count",
		"Host.java::Host.run",
		"Host.java::Host.flag",
		"Host.java::Host.execute",
	} {
		if got := memberOf[wantMember]; got != "Host.java::Host" {
			t.Errorf("%s member_of = %q, want Host.java::Host (all=%v)", wantMember, got, memberOf)
		}
	}
}

func TestCSharpExtractor_AnonymousClass(t *testing.T) {
	const src = `namespace App;

class Host {
    void Wire() {
        var p = new { Name = "x", Age = 5 };
        System.Console.WriteLine(p.Name);
    }
}
`
	res, err := NewCSharpExtractor().Extract("Host.cs", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	anon, extendsTo := anonTypeAndExtends(t, res)
	if anon.Language != "csharp" {
		t.Errorf("anonymous type language = %q, want csharp", anon.Language)
	}
	if want := "unresolved::object"; extendsTo != want {
		t.Errorf("anonymous type extends %q, want %q", extendsTo, want)
	}
}
