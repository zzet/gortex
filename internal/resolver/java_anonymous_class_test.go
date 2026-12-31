package resolver

import (
	"strings"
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

func TestJavaAnonymousClass_InterfaceBase(t *testing.T) {
	const ifaceSrc = `package app;

public interface Runnable {
  void run();
}
`
	const hostSrc = `package app;

public class Host {
  Runnable make() {
    return new Runnable() {
      @Override public void run() {}
    };
  }
}
`
	ext := languages.NewJavaExtractor()
	g := graph.New()
	for file, src := range map[string]string{
		"app/Runnable.java": ifaceSrc,
		"app/Host.java":     hostSrc,
	} {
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
	r.InferImplements()
	r.InferOverrides()

	anonID := "app/Host.java::Runnable$anon@5"
	runID := anonID + ".run"
	ifaceID := "app/Runnable.java::Runnable"

	if g.GetNode(anonID) == nil {
		t.Fatalf("missing anonymous class node %s", anonID)
	}
	if g.GetNode(runID) == nil {
		t.Fatalf("missing anonymous method node %s", runID)
	}

	var hasMemberOf bool
	for _, e := range g.GetOutEdges(runID) {
		if e.Kind == graph.EdgeMemberOf && e.To == anonID {
			hasMemberOf = true
		}
	}
	if !hasMemberOf {
		t.Errorf("expected %s EdgeMemberOf %s, got %v", runID, anonID, g.GetOutEdges(runID))
	}

	var hasExtends, hasImplements bool
	for _, e := range g.GetOutEdges(anonID) {
		if e.Kind == graph.EdgeExtends && e.To == ifaceID {
			hasExtends = true
		}
		if e.Kind == graph.EdgeImplements && e.To == ifaceID {
			hasImplements = true
		}
	}
	if !hasExtends {
		t.Errorf("expected %s EdgeExtends %s, got %v", anonID, ifaceID, g.GetOutEdges(anonID))
	}
	if !hasImplements {
		t.Errorf("expected %s EdgeImplements %s, got %v", anonID, ifaceID, g.GetOutEdges(anonID))
	}

	for _, e := range g.GetOutEdges("app/Host.java::Host") {
		if e.Kind == graph.EdgeImplements && e.To == ifaceID {
			t.Errorf("outer class Host should not implement %s via anonymous class member", ifaceID)
		}
	}
}

func TestJavaAnonymousClass_SameLineAcrossFiles(t *testing.T) {
	// Both A.java and B.java declare `new Runnable() { ... }` on line 5, so
	// both produce the synthetic name `Runnable$anon@5`. A's anonymous class
	// calls bare helper(), which only A's outer class declares, while B's
	// anonymous class declares its own helper().
	const srcA = `package app;

class HostA {
  void helper() {}
  Runnable r = new Runnable() {
    public void run() {
      helper();
    }
  };
}
`
	const srcB = `package app;

class HostB {
  void unrelated() {}
  Runnable r = new Runnable() {
    void helper() {}
    public void run() {}
  };
}
`
	ext := languages.NewJavaExtractor()
	g := graph.New()
	for file, src := range map[string]string{
		"app/A.java": srcA,
		"app/B.java": srcB,
	} {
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

	New(g).ResolveAll()

	callerID := "app/A.java::Runnable$anon@5.run"
	var targets []string
	for _, e := range g.GetOutEdges(callerID) {
		if e.Kind == graph.EdgeCalls {
			targets = append(targets, e.To)
		}
	}
	want := "app/A.java::HostA.helper"
	var found bool
	for _, to := range targets {
		if to == want {
			found = true
		}
		if to == "app/B.java::Runnable$anon@5.helper" {
			t.Errorf("A's bare helper() wrongly bound to B's same-line anonymous class: %v", targets)
		}
	}
	if !found {
		t.Errorf("expected A's bare helper() to bind to %s, got %v", want, targets)
	}
}

func TestJavaScope_OuterClassDoesNotLeakAcrossFiles(t *testing.T) {
	// A.java has a top-level Builder (empty scope_outer). B.java has a nested
	// Outer.Builder (scope_outer: Outer) where Outer declares helper(). C.java
	// adds a second helper() so global single-candidate resolution does not hide
	// a cross-file scope_outer leak.
	const srcA = `package a;

class Builder {
  void build() {
    helper();
  }
}
`
	const srcB = `package b;

class Outer {
  void helper() {}
  class Builder {}
}
`
	const srcC = `package c;

class Other {
  void helper() {}
}
`
	ext := languages.NewJavaExtractor()
	g := graph.New()
	for file, src := range map[string]string{
		"a/Builder.java": srcA,
		"b/Outer.java":   srcB,
		"c/Other.java":   srcC,
	} {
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
	caller := g.GetNode("a/Builder.java::Builder.build")
	if caller == nil {
		t.Fatal("missing caller a/Builder.java::Builder.build")
	}
	if outer := r.javaOuterClass(caller, "Builder"); outer != "" {
		t.Errorf("javaOuterClass(A.Builder) = %q, want empty (must not read B.java)", outer)
	}
	r.ResolveAll()
	for _, e := range g.GetOutEdges(caller.ID) {
		if e.Kind == graph.EdgeCalls && e.To == "b/Outer.java::Outer.helper" {
			t.Errorf("bare helper() in top-level a/Builder.java::Builder wrongly resolved to b/Outer.java::Outer.helper")
		}
	}
}

func TestJavaScope_ParentClassEmptyInCallerFileDoesNotLeakAcrossFiles(t *testing.T) {
	// A.java has Item with no superclass. B.java has Item extends Base where
	// Base declares helper(). javaParentClass must honor A.java's empty
	// metadata instead of falling through to B.java.
	const srcA = `package a;

class Item {
  void go() {
    helper();
  }
}
`
	const srcB = `package b;

class Base {
  void helper() {}
}

class Item extends Base {}
`
	ext := languages.NewJavaExtractor()
	g := graph.New()
	for file, src := range map[string]string{
		"a/Item.java": srcA,
		"b/Item.java": srcB,
	} {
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
	caller := g.GetNode("a/Item.java::Item.go")
	if caller == nil {
		t.Fatal("missing caller a/Item.java::Item.go")
	}
	if parent := r.javaParentClass(caller, "Item"); parent != "" {
		t.Errorf("javaParentClass(A.Item) = %q, want empty (must not fall through to B.java)", parent)
	}
}

func TestJavaAnonymousComparator_StaysUnresolvedAcrossClasses(t *testing.T) {
	const linkedTreeMap = `package com.google.gson.internal;

import java.util.AbstractMap;
import java.util.Comparator;

public final class LinkedTreeMap<K, V> extends AbstractMap<K, V> {
  private static final Comparator<Comparable> NATURAL_ORDER = new Comparator<Comparable>() {
    @Override
    public int compare(Comparable a, Comparable b) {
      return a.compareTo(b);
    }
  };
}
`
	const linkedHashTreeMapBoth = `package com.google.gson.internal;

import java.util.AbstractMap;
import java.util.Comparator;

public final class LinkedHashTreeMap<K, V> extends AbstractMap<K, V> {
  // Different line number from LinkedTreeMap so both anonymous classes have distinct synthetic names.
  private static final Comparator<Comparable> NATURAL_ORDER = new Comparator<Comparable>() {
    @Override
    public int compare(Comparable a, Comparable b) {
      return a.compareTo(b);
    }
  };

  Comparator<? super K> comparator;

  int find(K key, K nearestKey) {
    return comparator.compare(key, nearestKey);
  }
}
`
	const linkedHashTreeMapNoOwnAnon = `package com.google.gson.internal;

import java.util.AbstractMap;
import java.util.Comparator;

public final class LinkedHashTreeMap<K, V> extends AbstractMap<K, V> {
  Comparator<? super K> comparator;

  int find(K key, K nearestKey) {
    return comparator.compare(key, nearestKey);
  }
}
`

	for _, tc := range []struct {
		name    string
		lhtmSrc string
	}{
		{name: "two_anonymous_comparators", lhtmSrc: linkedHashTreeMapBoth},
		{name: "single_anonymous_comparator", lhtmSrc: linkedHashTreeMapNoOwnAnon},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ext := languages.NewJavaExtractor()
			g := graph.New()
			for file, src := range map[string]string{
				"com/google/gson/internal/LinkedTreeMap.java":     linkedTreeMap,
				"com/google/gson/internal/LinkedHashTreeMap.java": tc.lhtmSrc,
			} {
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

			New(g).ResolveAll()
			NewCrossRepo(g).ResolveAll()

			callerID := "com/google/gson/internal/LinkedHashTreeMap.java::LinkedHashTreeMap.find"
			var compareEdges []*graph.Edge
			for _, e := range g.GetOutEdges(callerID) {
				if e.Kind == graph.EdgeCalls {
					compareEdges = append(compareEdges, e)
				}
			}
			if len(compareEdges) != 1 {
				t.Fatalf("expected exactly 1 call edge from %s, got %d: %+v", callerID, len(compareEdges), compareEdges)
			}
			if compareEdges[0].To != "unresolved::*.compare" || compareEdges[0].IsSpeculative() {
				t.Fatalf("comparator.compare must stay unresolved (non-speculative), got to=%q origin=%q spec=%v",
					compareEdges[0].To, compareEdges[0].Origin, compareEdges[0].IsSpeculative())
			}
		})
	}
}

func TestJavaScope_ReceiverDecidesTheClass(t *testing.T) {
	const hostSrc = `package app;

import java.util.Objects;
import lib.Codec;

class Host extends Parent {
  static Host open(String name) { return null; }
  static boolean equals(Object a, Object b) { return a == b; }
  void close() {}
  void remove() {}
  void decode() {}

  static class Inner {
    void run(Stream s) {
      close();
      s.close();
      wrap(s).close();
      this.close();
      Registry.open("a");
      Host.open("b");
      Sub.make();
      Objects.equals(s, s);
      Codec.decode();
    }
  }

  Iterator iterator() {
    return new Iterator() {
      public void remove() {
        Host.this.remove();
        Host.this.inherited();
        delegate().remove();
        decode();
      }
    };
  }
}
`
	const otherSrc = `package app;

class Registry {
  static Registry open(String name) { return null; }
  void close() {}
  void remove() {}
}

class Factory { static void make() {} }

class Sub extends Factory {}

class Parent { void inherited() {} }

class Unrelated { static void make() {} void inherited() {} }
`
	// The Host file imports lib.Codec, which is not in the repository.
	const codecSrc = `package other;

class Codec { static void decode() {} }
`
	ext := languages.NewJavaExtractor()
	g := graph.New()
	for file, src := range map[string]string{
		"app/Host.java":    hostSrc,
		"app/Other.java":   otherSrc,
		"other/Codec.java": codecSrc,
	} {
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
	New(g).ResolveAll()

	const host = "app/Host.java::Host."
	want := map[int]string{
		15: host + "close",
		16: "unresolved::*.close",
		17: "unresolved::*.close",
		18: "unresolved::*.close",
		19: "app/Other.java::Registry.open",
		20: host + "open",
		21: "app/Other.java::Factory.make",
		22: "unresolved::*.equals",
		23: "unresolved::*.decode",
		30: host + "remove",
		31: "app/Other.java::Parent.inherited",
		32: "unresolved::*.remove",
		33: host + "decode",
	}
	got := map[int]string{}
	for _, e := range g.AllEdges() {
		if _, checked := want[e.Line]; checked && e.Kind == graph.EdgeCalls && e.FilePath == "app/Host.java" {
			if name := e.To[max(strings.LastIndexAny(e.To, ".:"), 0)+1:]; name != "wrap" && name != "delegate" {
				got[e.Line] = e.To
			}
		}
	}
	for line, to := range want {
		if got[line] != to {
			t.Errorf("line %d: call resolved to %q, want %q", line, got[line], to)
		}
	}
}
