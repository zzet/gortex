package languages

import (
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/tsitter/golang"
)

func TestGoLocalNamesDeclared(t *testing.T) {
	for _, tc := range []struct {
		name, decl string
		want       bool
	}{
		{"nothing", `func run() { f("") }`, false},
		{"part of other names", `func run(t T, ff int) { _ = t.f; _ = ff; f("") }`, false},
		{"parameter", `func run(f func(string)) { f("") }`, true},
		{"parameter of a method", `func (t T) run(f func(string)) { f("") }`, true},
		{"receiver", `func (f T) run() { f("") }`, true},
		{"named result", `func run() (f func(string)) { f(""); return }`, true},
		{"var", `func run() { var f func(string); f("") }`, true},
		{"var in a group", `func run() { var ( a int; f func(string) ); f("") }`, true},
		{"var in its own value", `func run() { var f = f("") }`, false},
		{"type switch alias", `func run(v any) { switch f := v.(type) { case func(string): f("") } }`, true},
		{"type switch value", `func run() { switch f := f("").(type) { case int: _ = f } }`, false},
		{"after a type switch", `func run(v any) { switch f := v.(type) { case int: _ = f }; f("") }`, false},
		{"select receive", `func run(c chan func(string)) { select { case f := <-c: f("") } }`, true},
		{"other select case", `func run(c chan func(string)) { select { case f := <-c: _ = f; case <-c: f("") } }`, false},
		{"receive into another variable", `func run(c chan int) { select { case x := <-c: _ = x; f("") } }`, false},
		{"inside a block", `func run() { { f := func(string) {}; f("") } }`, true},
		{"after a block", `func run() { { f := 1; _ = f }; f("") }`, false},
		{"after a closure", `func run() { func() { f := 1; _ = f }(); f("") }`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := []byte("package p\n\n" + tc.decl + "\n")
			tree, err := parser.ParseFile(src, golang.GetLanguage())
			if err != nil {
				t.Fatal(err)
			}
			defer tree.Close()
			locals := &goLocalNames{decl: tree.RootNode().NamedChild(1), src: src}
			call := strings.Index(string(src), `f("")`)
			if got := locals.declared("f", uint32(call)); got != tc.want {
				t.Errorf("declared = %v, want %v", got, tc.want)
			}
		})
	}
}
