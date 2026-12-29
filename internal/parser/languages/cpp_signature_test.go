package languages

import (
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func cppNodeMeta(t *testing.T, src, nodeID string) map[string]any {
	t.Helper()
	res, err := NewCppExtractor().Extract("t.cpp", []byte(src))
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	for _, n := range res.Nodes {
		if n.ID == nodeID {
			return n.Meta
		}
	}
	t.Fatalf("node %q not found; nodes: %v", nodeID, func() []string {
		var ids []string
		for _, n := range res.Nodes {
			if n.Kind == graph.KindFunction || n.Kind == graph.KindMethod {
				ids = append(ids, n.ID)
			}
		}
		return ids
	}())
	return nil
}

func TestExtractCppSignature_FreeFunctions(t *testing.T) {
	src := `void f(int x, double y) { }
void g(int x, int y) { }
`
	fm := cppNodeMeta(t, src, "t.cpp::f")
	if fm["cpp_param_types"] != "int,double" {
		t.Errorf("f param types = %v, want int,double", fm["cpp_param_types"])
	}
	if fm["cpp_sig"] != "1" {
		t.Errorf("f must carry cpp_sig marker")
	}
}

func TestExtractCppSignature_Shapes(t *testing.T) {
	src := `struct Foo {};
void h(const Foo& a, Foo* b) { }
`
	m := cppNodeMeta(t, src, "t.cpp::h")
	// const Foo& → cl (const lvalue-ref); Foo* → p
	if m["cpp_param_shapes"] != "cl,p" {
		t.Errorf("h param shapes = %v, want cl,p", m["cpp_param_shapes"])
	}
	if m["cpp_param_types"] != "Foo,Foo" {
		t.Errorf("h param types = %v, want Foo,Foo", m["cpp_param_types"])
	}
}

func TestExtractCppSignature_DefaultsVariadicVoid(t *testing.T) {
	defm := cppNodeMeta(t, "void d(int x, int y = 0) { }\n", "t.cpp::d")
	if defm["cpp_param_types"] != "int,int" {
		t.Errorf("d types = %v", defm["cpp_param_types"])
	}
	if got := defm["cpp_req_params"]; got != 1 {
		t.Errorf("d req params = %v, want 1 (one default)", got)
	}

	varm := cppNodeMeta(t, "void v(int x, ...) { }\n", "t.cpp::v")
	if varm["cpp_variadic"] != "1" {
		t.Errorf("v must be variadic, meta=%v", varm)
	}

	voidm := cppNodeMeta(t, "void e(void) { }\n", "t.cpp::e")
	if _, has := voidm["cpp_param_types"]; has {
		t.Errorf("e(void) must have zero params, got %v", voidm["cpp_param_types"])
	}
	if voidm["cpp_sig"] != "1" {
		t.Errorf("e must still carry cpp_sig marker")
	}
}

func TestExtractCppSignature_AnnotatedParameters(t *testing.T) {
	m := cppNodeMeta(t, "void copy(_In_reads_(n) const int* src, size_t n, int* dst) { }\n", "t.cpp::copy")
	if m["cpp_param_types"] != "int,unsigned,int" {
		t.Errorf("copy param types = %v, want int,unsigned,int", m["cpp_param_types"])
	}
}

func TestCppCallArgTypes(t *testing.T) {
	src := `template <typename... T>
void run(T... rest) {
  one(/* first */ 1, "two" /* last */);
  two(std::pair<int, int>(1, 2), x);
  three(1.5, rest...);
  four();
  five("%" PRId64, 1);
}
`
	want := map[string]string{
		"one":   "int,string",
		"two":   "std::pair<int  int>,?",
		"three": "double,...",
		"four":  "",
		"five":  "?,int",
	}
	res, err := NewCppExtractor().Extract("t.cpp", []byte(src))
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	for _, e := range res.Edges {
		name := strings.TrimPrefix(e.To, "unresolved::")
		types, ok := want[name]
		if e.Kind != graph.EdgeCalls || !ok {
			continue
		}
		if got, _ := e.Meta["scope_arg_types"].(string); got != types {
			t.Errorf("arguments of %s = %q, want %q", name, got, types)
		}
		delete(want, name)
	}
	if len(want) > 0 {
		t.Errorf("calls not found: %v", want)
	}
}
