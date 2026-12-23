package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/tsitter/kotlin"
)

func TestKotlinExtractor_ReceiverTypeFromScope(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want any // receiver_type on the call to `go`, nil when it must stay untyped
	}{
		{"constructor property", `class A(private val x: Foo) {
    fun m() { x.go() }
}`, "Foo"},
		{"nullable constructor property", `class A(val x: Foo?) {
    fun m() { x?.go() }
}`, "Foo"},
		{"constructor property seen from an inner class", `class A(val x: Foo) {
    inner class B {
        fun m() { x.go() }
    }
}`, "Foo"},
		{"constructor property seen from an anonymous object", `class A(val x: Foo) {
    fun m() = object : Runnable {
        override fun run() { x.go() }
    }
}`, "Foo"},
		{"function parameter", `fun m(x: Foo) { x.go() }`, "Foo"},
		{"function parameter, expression body", `fun m(x: Foo) = x.go()`, "Foo"},
		{"generic type drops its arguments", `fun m(x: Foo<Bar>) { x.go() }`, "Foo"},
		{"qualified type keeps its last segment", `fun m(x: Outer.Foo) { x.go() }`, "Foo"},
		{"function parameter inside a lambda", `fun m(x: Foo) { run { x.go() } }`, "Foo"},
		{"anonymous function parameter", `fun m() { val f = fun(x: Foo) { x.go() } }`, "Foo"},
		{"chain starting at a parameter", `class Foo {
    fun next(): Bar = Bar()
}

fun m(x: Foo) { x.next().go() }`, "Bar"},

		{"bare call in an extension function", `fun Foo.m() = go()`, "Foo"},
		{"bare call in a generic extension function", `fun <T> Foo<T>.m() { go() }`, "Foo"},

		{"parameter hides a constructor property", `class A(val x: Bar) {
    fun m(x: Foo) { x.go() }
}`, "Foo"},
		{"local variable hides a parameter", `fun m(x: Bar) { val x: Foo = make(); x.go() }`, "Foo"},
		{"body property hides an outer constructor property", `class A(val x: Bar) {
    inner class B {
        val x: Foo = make()
        fun m() { x.go() }
    }
}`, "Foo"},
		{"same parameter name in two functions", `fun a(x: Bar) { x.stop() }
fun b(x: Foo) { x.go() }
fun c(x: Bar) { x.stop() }`, "Foo"},

		{"primitive parameter does not take another function's type", `fun a() { val x: Foo = make(); x.stop() }
fun b(x: String) { x.go() }`, nil},
		{"function with the same name as a parameter", `fun m(x: Foo) { x().go() }`, nil},
		{"vararg parameter is an array", `fun m(vararg x: Foo) { x.go() }`, nil},
		{"function-typed parameter", `fun m(x: (Int) -> Foo) { x.go() }`, nil},
		{"type parameter of the function", `fun <T : Foo> m(x: T) { x.go() }`, nil},
		{"type parameter of the class", `class A<T>(val x: T) {
    fun m() { x.go() }
}`, nil},
		{"loop variable hides a parameter", `fun m(x: Foo) { for (x in items) { x.go() } }`, nil},
		{"lambda parameter hides a parameter", `fun m(x: Foo) { items.map { x -> x.go() } }`, nil},
		{"when subject hides a parameter", `fun m(x: Foo) { when (val x = make()) { else -> x.go() } }`, nil},
		{"destructured local hides a parameter", `fun m(x: Foo) { val (x, y) = make(); x.go() }`, nil},
		{"bare call to a function in the same file", "fun go() {}\n\nfun Foo.m() { go() }", nil},
		{"bare call to a function-typed parameter", `fun Foo.m(go: () -> Unit) { go() }`, nil},
		{"bare call in a lambda in an extension function", `fun Foo.m() { with(other) { go() } }`, nil},
		{"bare call in an extension function on a type parameter", `fun <T> T.m() { go() }`, nil},
		{"bare call in a plain function", `fun m() { go() }`, nil},
		{"caught exception hides a parameter", `fun m(x: Foo) { try { run() } catch (x: Oops) { x.go() } }`, nil},
		{"plain constructor parameter is not visible in a method", `class A(x: Foo) {
    fun m() { x.go() }
}`, nil},
		{"constructor property is not visible in a nested class", `class A(val x: Foo) {
    class B {
        fun m() { x.go() }
    }
}`, nil},
		{"constructor property is not visible in a companion", `class A(val x: Foo) {
    companion object {
        fun m() { x.go() }
    }
}`, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := []byte(tt.src + "\n")
			tree, err := parser.ParseFile(src, kotlin.GetLanguage())
			require.NoError(t, err)
			defer tree.Close()
			require.False(t, tree.RootNode().HasError(), "the snippet must parse without errors")

			result, err := NewKotlinExtractor().Extract("app.kt", src)
			require.NoError(t, err)
			call := kotlinCallEdgeTo(result, "go")
			require.NotNil(t, call, "expected a call edge to go")
			assert.Equal(t, tt.want, call.Meta["receiver_type"])
		})
	}
}
