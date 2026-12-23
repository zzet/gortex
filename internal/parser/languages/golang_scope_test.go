package languages

import (
	"reflect"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// A receiver takes its type from the declaration Go's scope rules pick at its
// position. A declaration whose type is not inferred still hides the ones
// outside it: the receiver then has no type, never another variable's.
//
// Every call in a case has its own method name; want maps it to the expected
// receiver_type, "" for none.
func TestGoReceiverTypeFollowsScopes(t *testing.T) {
	cases := map[string]struct {
		src  string
		want map[string]string
	}{
		"same local name in two functions": {`
func a() { s := &Alpha{}; s.InA() }
func b() { s := &Beta{}; s.InB() }
func c() { s.InC() }
`, map[string]string{"InA": "Alpha", "InB": "Beta", "InC": ""}},

		"local shadows a package variable": {`
var s *Alpha
func a() { s.Before(); s := &Beta{}; s.After() }
func b() { s.Other() }
`, map[string]string{"Before": "Alpha", "After": "Beta", "Other": "Alpha"}},

		"declaration of unknown type hides": {`
var s *Alpha
func a() { s := pick(); s.Short() }
func b() { var s = pick(); s.Var() }
func c() { s := &Beta{}; { s := pick(); s.Inner() }; s.Outer() }
func d(s int) { s.Param() }
func e() (s error) { s.Result(); return }
func f() { const s = 1; s.Const() }
`, map[string]string{"Short": "", "Var": "", "Inner": "", "Outer": "Beta", "Param": "", "Result": "", "Const": ""}},

		"inner blocks": {`
func a(on bool) {
	s := &Alpha{}
	if on { s := &Beta{}; s.InIf() } else { s.InElse() }
	for { s := &Gamma{}; s.InFor(); break }
	switch { case on: s := &Beta{}; s.InCase(); default: s.InDefault() }
	select { default: s := &Gamma{}; s.InSelect() }
	s.After()
}
`, map[string]string{"InIf": "Beta", "InElse": "Alpha", "InFor": "Gamma", "InCase": "Beta", "InDefault": "Alpha", "InSelect": "Gamma", "After": "Alpha"}},

		"statement headers": {`
func a() {
	s := &Alpha{}
	if s := NewBeta(); s.Cond() { s.Then() } else if s.Cond2() { s.Else() }
	for s := NewGamma(); s.Next(); s.Step() { s.Body() }
	switch s := NewBeta(); s.Tag() { case 1: s.Clause() }
	s.After()
}
`, map[string]string{"Cond": "Beta", "Then": "Beta", "Cond2": "Beta", "Else": "Beta", "Next": "Gamma", "Step": "Gamma", "Body": "Gamma", "Tag": "Beta", "Clause": "Beta", "After": "Alpha"}},

		"a second := in the same scope assigns": {`
func a() { s := &Alpha{}; s, err := NewBeta(); s.Again(); err.Err() }
func b(s *Alpha) { s, err := NewBeta(); s.Param(); err.Err2() }
func c() (s *Alpha, err error) { s, n := NewBeta(); s.Result(); n.N(); return }
`, map[string]string{"Again": "Alpha", "Err": "", "Param": "Alpha", "Err2": "", "Result": "Alpha", "N": ""}},

		"a declaration's own value reads the outer name": {`
func a() { s := &Alpha{}; { s := NewBeta(s.Arg()); s.New() } }
`, map[string]string{"Arg": "Alpha", "New": "Beta"}},

		"names and values pair up": {`
func a() { s, u := &Alpha{}, &Beta{}; s.One(); u.Two() }
func b() { var s, u *Alpha; s.Three(); u.Four() }
func c() { var ( s Alpha; u = &Beta{} ); s.Five(); u.Six() }
`, map[string]string{"One": "Alpha", "Two": "Beta", "Three": "Alpha", "Four": "Alpha", "Five": "Alpha", "Six": "Beta"}},

		"closures": {`
var hook = func(s *Gamma) { use(s.PkgField); use(s.PkgField2) }
func a() {
	s := &Alpha{}
	run(func() { s.Captured(); s := &Beta{}; s.Own() })
	run(func(s *Gamma) { s.Param() })
	run(func(s int) { s.Untyped() })
	run(func() (s *Beta) { s.Result(); return })
	s.After()
}
`, map[string]string{"Captured": "Alpha", "Own": "Beta", "Param": "Gamma", "Untyped": "", "Result": "Beta", "After": "Alpha", "PkgField": "Gamma"}},

		"type switch, range and receive variables": {`
var s *Alpha
func a(v any) {
	switch s := v.(type) {
	case *Beta: s.One()
	case *Alpha, *Gamma: s.Many()
	default: s.Default()
	}
	s.AfterSwitch()
	for _, s := range s.Items() { s.Elem() }
	for s = range s.Items2() { s.Assigned() }
	select { case s := <-ch: s.Received(); case s = <-ch: s.Reused() }
	s.After()
}
`, map[string]string{"One": "Beta", "Many": "", "Default": "", "AfterSwitch": "Alpha", "Items": "Alpha", "Elem": "", "Items2": "Alpha", "Assigned": "Alpha", "Received": "", "Reused": "Alpha", "After": "Alpha"}},

		"values of functions in the file and assertions": {`
func open() (*Alpha, error) { return nil, nil }
func both() (x, y *Beta, n int) { return }
func NewAlpha() Beta { return Beta{} }
func gen[T any]() T { var t T; return t }
func a() { s, err := open(); s.One(); err.Err() }
func b() { x, y, n := both(); x.X(); y.Y(); n.N() }
func c() { s := NewAlpha(); s.Declared() }
func d() { s := gen[int](); s.Generic(); u := gen(); u.Inferred() }
func e(v any) { s, ok := v.(*Alpha); s.Asserted(); ok.Ok() }
func f(open func() int) { s := open(); s.Hidden() }
`, map[string]string{"One": "Alpha", "Err": "", "X": "Beta", "Y": "Beta", "N": "", "Declared": "Beta", "Generic": "", "Inferred": "", "Asserted": "Alpha", "Ok": "", "Hidden": ""}},

		"written types": {`
func a(p atomic.Pointer[pkg.Alpha], i interface{ M() pkg.Beta }, l []pkg.Alpha, g *Box[int]) { p.P(); i.I(); l.L(); g.G() }
`, map[string]string{"P": "Pointer", "I": "", "L": "", "G": "Box"}},

		"chained receivers": {`
type Alpha struct{}
func (a *Alpha) Next() *Beta { return nil }
type Gamma struct{}
func (g *Gamma) Next() *Alpha { return nil }
func a() { s := &Alpha{}; s.Next().InA() }
func b() { s := &Gamma{}; s.Next().InB() }
func c() { s := pick(); s.Next().InC() }
`, map[string]string{"InA": "Beta", "InB": "Alpha", "InC": ""}},

		"field reads and writes": {`
func a() { s := &Alpha{}; s.WriteA = 1; use(s.ArgA) }
func b() { s := &Beta{}; s.WriteB++; _ = T{F: s.LitB} }
func c() (int, int) { s := pick(); return s.RetC, 1 }
`, map[string]string{"WriteA": "Alpha", "ArgA": "Alpha", "WriteB": "Beta", "LitB": "Beta", "RetC": ""}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			result, err := NewGoExtractor().Extract("p.go", []byte("package p\n"+tc.src))
			if err != nil {
				t.Fatal(err)
			}
			seen := map[string]bool{}
			for _, e := range result.Edges {
				const prefix = "unresolved::*."
				if len(e.To) <= len(prefix) || e.To[:len(prefix)] != prefix {
					continue
				}
				name := e.To[len(prefix):]
				want, ok := tc.want[name]
				if !ok {
					continue
				}
				seen[name] = true
				if got, _ := e.Meta["receiver_type"].(string); got != want {
					t.Errorf("%s: receiver_type = %q, want %q", name, got, want)
				}
			}
			for name := range tc.want {
				if !seen[name] {
					t.Errorf("no edge for %s", name)
				}
			}
		})
	}
}

// A local that hides an import is a variable: its call is no call into the
// package.
func TestGoLocalHidesImport(t *testing.T) {
	result, err := NewGoExtractor().Extract("p.go", []byte(`package p
import "net/url"
func a() { url.Parse("x") }
func b() { url := &Alpha{}; url.Local() }
func c(url *Beta) { url.Param() }
`))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"unresolved::extern::net/url::Parse": "", "unresolved::*.Local": "Alpha", "unresolved::*.Param": "Beta"}
	for _, e := range result.Edges {
		if e.Kind != graph.EdgeCalls {
			continue
		}
		typ, ok := want[e.To]
		if !ok {
			t.Errorf("unexpected call to %s", e.To)
			continue
		}
		if got, _ := e.Meta["receiver_type"].(string); got != typ {
			t.Errorf("%s: receiver_type = %q, want %q", e.To, got, typ)
		}
		delete(want, e.To)
	}
	if len(want) != 0 {
		t.Errorf("missing calls: %v", want)
	}
}

// gRPC client stubs and server implementations are read from the same scopes.
func TestGoGRPCFollowsScopes(t *testing.T) {
	result, err := NewGoExtractor().Extract("p.go", []byte(`package p
func a() { c := pb.NewUsersClient(conn); c.StubA() }
func b() { c := pb.NewOrdersClient(conn); c.StubB() }
func d() { c := &Alpha{}; c.Plain() }
func e() { impl := &Alpha{}; pb.RegisterUsersServer(srv, impl) }
func f() { impl := &Beta{}; pb.RegisterOrdersServer(srv, impl) }
func g() { impl := pick(); pb.RegisterItemsServer(srv, impl) }
`))
	if err != nil {
		t.Fatal(err)
	}
	targets, impls := map[string]bool{}, map[string]any{}
	for _, e := range result.Edges {
		if e.Kind == graph.EdgeCalls {
			targets[e.To] = true
			if svc, ok := e.Meta["grpc_register_service"].(string); ok {
				impls[svc] = e.Meta["grpc_register_impl"]
			}
		}
	}
	for _, want := range []string{"unresolved::grpc::Users::StubA", "unresolved::grpc::Orders::StubB", "unresolved::*.Plain"} {
		if !targets[want] {
			t.Errorf("no call to %s in %v", want, targets)
		}
	}
	if len(impls) != 2 || impls["Users"] != "Alpha" || impls["Orders"] != "Beta" {
		t.Errorf("registered implementations = %v", impls)
	}
}

// A receiver keeps the import path of the package its type is written with, and
// a type records what it embeds.
func TestGoReceiverImportAndEmbeds(t *testing.T) {
	res, err := NewGoExtractor().Extract("p.go", []byte(`package p
import (
	"example.com/app/store"
	core "example.com/api/core/v1"
	"example.com/log/v2"
	"gopkg.in/yaml.v3"
)
var shared store.Store
type Plain struct{ field core.Node }
type Mixed struct { *core.Node; store.List[int]; Plain; named Plain }
type Iface interface { core.Getter; Plain2; M(); ~int | string }
type Same = store.Store
func a(n *core.Node) { n.Param() }
func b() { s := store.NewStore(); s.Constructed() }
func c() { s := &store.Store{}; s.Literal(); s.Get().Chained() }
func d() { shared.Package() }
func e(p *Plain) { p.Local() }
func f(store *Plain) { s := store.NewStore(); s.Hidden() }
func g() { log.Info() }
func h() { yaml.Marshal() }
func i() { s := store.Open(); s.OfImported() }
func j() { _, s := load(); s.LaterResult() }
func k(load func() any) { s := load(); s.OfLocal() }
func l() { b := len("x"); b.OfBuiltin() }
func result() (*store.Store, []Plain, error) { return nil, nil, nil }
func NewX() *Plain { return nil }
`))
	if err != nil {
		t.Fatal(err)
	}
	receivers, functions := map[string][2]string{}, map[string][2]string{}
	targets := map[string]bool{}
	for _, e := range res.Edges {
		if e.Kind != graph.EdgeCalls {
			continue
		}
		targets[e.To] = true
		typ, _ := e.Meta["receiver_type"].(string)
		pkg, _ := e.Meta[graph.MetaReceiverImport].(string)
		method := strings.TrimPrefix(e.To, "unresolved::*.")
		receivers[method] = [2]string{typ, pkg}
		if fn, ok := e.Meta[graph.MetaReceiverFunc].(string); ok {
			functions[method] = [2]string{fn, pkg}
		}
	}
	if want := map[string][2]string{
		"OfImported":  {"Open", "example.com/app/store"},
		"LaterResult": {"load#1", ""},
	}; !reflect.DeepEqual(functions, want) {
		t.Errorf("receivers from functions = %v, want %v", functions, want)
	}
	for method, want := range map[string][2]string{
		"Param":       {"Node", "example.com/api/core/v1"},
		"Constructed": {"Store", "example.com/app/store"},
		"Literal":     {"Store", "example.com/app/store"},
		"Chained":     {"", ""},
		"Package":     {"Store", "example.com/app/store"},
		"Local":       {"Plain", ""},
		"Hidden":      {"Store", ""},
	} {
		if receivers[method] != want {
			t.Errorf("%s: receiver = %v, want %v", method, receivers[method], want)
		}
	}
	for _, to := range []string{
		"unresolved::extern::example.com/log/v2::Info",
		"unresolved::extern::gopkg.in/yaml.v3::Marshal",
	} {
		if !targets[to] {
			t.Errorf("no call to %s", to)
		}
	}
	embeds := map[string][]string{}
	for _, n := range res.Nodes {
		if n.ID == "p.go::Plain.field" && n.Meta[graph.MetaFieldTypeImport] != "example.com/api/core/v1" {
			t.Errorf("field type import = %v", n.Meta[graph.MetaFieldTypeImport])
		}
		if want := []string{"example.com/app/store.Store", "", ""}; n.Name == "result" && !reflect.DeepEqual(n.Meta[graph.MetaResultTypes], want) {
			t.Errorf("result types = %v, want %v", n.Meta[graph.MetaResultTypes], want)
		}
		if v, ok := n.Meta[graph.MetaEmbeds].([]string); ok {
			embeds[n.Name] = v
		}
	}
	if want := map[string][]string{
		"Mixed": {"example.com/api/core/v1.Node", "example.com/app/store.List", "Plain"},
		"Iface": {"example.com/api/core/v1.Getter", "Plain2"},
		"Same":  {"example.com/app/store.Store"},
	}; !reflect.DeepEqual(embeds, want) {
		t.Errorf("embeds = %v, want %v", embeds, want)
	}
}

// Without an alias a file does not say what name an import introduces. A type
// of a package it calls by a name no import explains is marked, never taken for
// one of the file's own package.
func TestGoReceiverImportNames(t *testing.T) {
	res, err := NewGoExtractor().Extract("p.go", []byte(`package p
import (
	"k8s.io/api/core/v1"
	"k8s.io/klog/v2"
	"k8s.io/api/autoscaling/v2"
	"example.com/app/autoscaling"
	"example.com/go-store"
)
type Node struct{ store.Node; other store.Node }
func a(x *v1.Node) { x.Versioned() }
func b(x klog.Node) { x.Module() }
func c(x autoscaling.Node) { x.Named() }
func d(x *store.Node) { x.Unexplained() }
func e() { x := store.NewNode(); x.Constructed() }
func f() store.Node { return store.Node{} }
func g(x *Node) { x.Own() }
func h(x v2.Node) { x.Ambiguous() }
`))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"Versioned":   "k8s.io/api/core/v1",
		"Module":      "k8s.io/klog/v2",
		"Named":       "example.com/app/autoscaling",
		"Unexplained": "?store",
		"Constructed": "?store",
		"Own":         "",
		"Ambiguous":   "?v2", // klog's or autoscaling's
	}
	for _, e := range res.Edges {
		method := strings.TrimPrefix(e.To, "unresolved::*.")
		pkg, ok := want[method]
		if !ok || e.Kind != graph.EdgeCalls {
			continue
		}
		if got, _ := e.Meta[graph.MetaReceiverImport].(string); got != pkg || e.Meta["receiver_type"] != "Node" {
			t.Errorf("%s: receiver = %v of %q, want Node of %q", method, e.Meta["receiver_type"], got, pkg)
		}
		delete(want, method)
	}
	if len(want) != 0 {
		t.Errorf("missing calls: %v", want)
	}
	for _, n := range res.Nodes {
		switch n.ID {
		case "p.go::Node":
			if !reflect.DeepEqual(n.Meta[graph.MetaEmbeds], []string{"?store.Node"}) {
				t.Errorf("embeds = %v", n.Meta[graph.MetaEmbeds])
			}
		case "p.go::Node.other":
			if n.Meta[graph.MetaFieldTypeImport] != "?store" {
				t.Errorf("field type import = %v", n.Meta[graph.MetaFieldTypeImport])
			}
		case "p.go::f":
			if !reflect.DeepEqual(n.Meta[graph.MetaResultTypes], []string{"?store.Node"}) {
				t.Errorf("result types = %v", n.Meta[graph.MetaResultTypes])
			}
		}
	}
}

// A file is saved while it is being typed: any part can be missing.
func TestGoExtractHalfTyped(t *testing.T) {
	src := `package p
import "example.com/store"
type T struct { store.Node; f *store.Node; g []store.Node }
func (t *T) M(a store.Node, b ...*store.Node) (*store.Node, error) {
	x, err := store.NewNode(), store.Open()
	y := &store.Node{}
	var z store.Node = store.Get().Next()
	switch v := a.(type) { case *store.Node: v.Name() }
	w, ok := a.(*store.Node)
	return x.y(), t.f.Call(func(q store.Node) { q.Do() })
}
`
	for i := range len(src) {
		for _, text := range []string{src[:i], src[:i] + src[min(i+6, len(src)):]} {
			if _, err := NewGoExtractor().Extract("p.go", []byte(text)); err != nil {
				t.Fatalf("%q: %v", text, err)
			}
		}
	}
}
