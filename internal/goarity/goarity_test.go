package goarity

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChanges(t *testing.T) {
	cases := []struct {
		name          string
		before, after string
		want          map[string]string
	}{
		{"parameter added", "func Greet(name string) {}", "func Greet(name, title string) {}",
			map[string]string{"Greet": "2 arguments"}},
		{"parameter removed", "func Greet(a, b int) {}", "func Greet(a int) {}",
			map[string]string{"Greet": "1 argument"}},
		{"became variadic", "func Greet(a int) {}", "func Greet(a int, rest ...string) {}",
			map[string]string{"Greet": "at least 1 argument"}},
		{"method on a generic receiver", "func (s *Set[T]) Add(v T) {}", "func (s *Set[T]) Add(v T, n int) {}",
			map[string]string{"Set.Add": "2 arguments"}},
		{"same name on another type is separate", "func (A) M() {}\nfunc (B) M() {}", "func (A) M() {}\nfunc (B) M(x int) {}",
			map[string]string{"B.M": "1 argument"}},
		{"unnamed parameters", "func F(int) {}", "func F(int, string) {}",
			map[string]string{"F": "2 arguments"}},
		{"type only", "func F(a int) {}", "func F(a string) {}", nil},
		{"rename of a parameter", "func F(a int) {}", "func F(b int) {}", nil},
		{"body only", "func F() {}", "func F() { println() }", nil},
		{"new function", "", "func F(a int) {}", nil},
		{"removed function", "func F(a int) {}", "", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Changes([]byte("package p\n"+tc.before), []byte("package p\n"+tc.after))
			require.NoError(t, err)
			require.Len(t, got, len(tc.want))
			for _, c := range got {
				assert.Equal(t, tc.want[c.String()], c.New.String(), c.String())
				assert.Equal(t, "p", c.Package)
			}
		})
	}

	_, err := Changes([]byte("package p\nfunc F( {"), []byte("package p"))
	require.Error(t, err)
	_, err = Changes([]byte("package p"), []byte("package p\nfunc F( {"))
	require.Error(t, err)
}

func TestAccepts(t *testing.T) {
	fixed, variadic := Arity{Params: 2}, Arity{Params: 2, Variadic: true}
	cases := []struct {
		name  string
		arity Arity
		call  Call
		want  bool
	}{
		{"exact", fixed, Call{Args: 2}, true},
		{"too few", fixed, Call{Args: 1}, false},
		{"too many", fixed, Call{Args: 3}, false},
		{"spread into a fixed list", fixed, Call{Args: 2, Spread: true}, false},
		{"variadic part omitted", variadic, Call{Args: 1}, true},
		{"variadic part filled", variadic, Call{Args: 5}, true},
		{"variadic misses a fixed argument", variadic, Call{Args: 0}, false},
		{"spread in place", variadic, Call{Args: 2, Spread: true}, true},
		{"spread too early", variadic, Call{Args: 1, Spread: true}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.arity.Accepts(tc.call))
		})
	}
}

func TestCalls(t *testing.T) {
	greet := Callee{Func: Func{Name: "Greet"}, Package: "demo", ImportPath: "example.com/x/demo"}
	closer := Callee{Func: Func{Receiver: "File", Name: "Close"}, Package: "demo", ImportPath: "example.com/x/demo"}
	cases := []struct {
		name        string
		callee      Callee
		samePackage bool
		src         string
		want        []Call
	}{
		{"same package", greet, true,
			"package demo\nfunc f() {\n\tGreet(1)\n\tGreet(1, 2)\n\tGreet(xs...)\n\tGreet[int](1)\n}",
			[]Call{{Line: 3, Args: 1}, {Line: 4, Args: 2}, {Line: 5, Args: 1, Spread: true}, {Line: 6, Args: 1}}},
		{"a lone nested call is unclear", greet, true,
			"package demo\nfunc f() {\n\tGreet(g())\n\tGreet(g(), 1)\n}",
			[]Call{{Line: 3, Args: 1, Unclear: true}, {Line: 4, Args: 2}}},
		{"shadowed by a local", greet, true,
			"package demo\nfunc f(Greet func()) { Greet() }", nil},
		{"a method of the same name", greet, true,
			"package demo\nfunc f(x T) { x.Greet() }", nil},
		{"external test package needs the import", greet, true,
			"package demo_test\nimport \"example.com/x/demo\"\nfunc f() {\n\tdemo.Greet(1)\n\tGreet(1)\n}",
			[]Call{{Line: 4, Args: 1}}},
		{"aliased import", greet, false,
			"package main\nimport d \"example.com/x/demo\"\nfunc f() { d.Greet() }",
			[]Call{{Line: 3}}},
		{"another package of the same name", greet, false,
			"package main\nimport \"example.com/y/demo\"\nfunc f() { demo.Greet() }", nil},
		{"import shadowed by a local", greet, false,
			"package main\nimport \"example.com/x/demo\"\nvar _ = demo.X\nfunc f(demo T) { demo.Greet() }", nil},
		{"method calls, not method expressions", closer, true,
			"package demo\nfunc f(a, b *File) {\n\ta.Close()\n\tb.c.Close(1)\n\t(*File).Close(a)\n\tFile.Close(a)\n\tClose()\n}",
			[]Call{{Line: 3}, {Line: 4, Args: 1}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Calls([]byte(tc.src), tc.callee, tc.samePackage)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}

	_, err := Calls([]byte("package demo\nfunc f( {"), greet, true)
	require.Error(t, err)
}
