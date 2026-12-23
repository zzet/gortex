package languages

import (
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func fnPtrReg(edges []*graph.Edge, st, field string) *graph.Edge {
	for _, e := range edges {
		if e.Kind != graph.EdgeReferences || e.Meta == nil {
			continue
		}
		if v, _ := e.Meta["via"].(string); v != "fn-pointer-reg" {
			continue
		}
		s, _ := e.Meta["fnptr_struct"].(string)
		f, _ := e.Meta["fnptr_field"].(string)
		if s == st && f == field {
			return e
		}
	}
	return nil
}

func fnPtrRegFn(edges []*graph.Edge, fn string) *graph.Edge {
	for _, e := range edges {
		if e.Meta == nil {
			continue
		}
		if v, _ := e.Meta["via"].(string); v != "fn-pointer-reg" {
			continue
		}
		if f, _ := e.Meta["fnptr_fn"].(string); f == fn {
			return e
		}
	}
	return nil
}

func fnPtrDisp(edges []*graph.Edge, st, field string) *graph.Edge {
	for _, e := range edges {
		if e.Kind != graph.EdgeCalls || e.Meta == nil {
			continue
		}
		if v, _ := e.Meta["via"].(string); v != "fn-pointer-dispatch" {
			continue
		}
		s, _ := e.Meta["fnptr_struct"].(string)
		f, _ := e.Meta["fnptr_field"].(string)
		if s == st && f == field {
			return e
		}
	}
	return nil
}

func TestCFnPtr_CommandTablePattern(t *testing.T) {
	src := `typedef int (*cmd_fn)(int, char**);
struct cmd { char *name; int (*fn)(int,char**); };
int cmd_add(int a, char**b){return 0;}
int cmd_rm(int a, char**b){return 0;}
static struct cmd cmds[] = { {"add", cmd_add}, {"rm", cmd_rm} };
int run(int i, int argc, char **argv) {
  return cmds[i].fn(argc, argv);
}
`
	res, err := NewCExtractor().Extract("cmds.c", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if fnPtrRegFn(res.Edges, "cmd_add") == nil || fnPtrRegFn(res.Edges, "cmd_rm") == nil {
		t.Errorf("positional registrations for cmd_add/cmd_rm not captured")
	}
	d := fnPtrDisp(res.Edges, "cmd", "fn")
	if d == nil {
		t.Fatalf("dispatch placeholder for cmds[i].fn() not stamped")
	}
	if d.From != "cmds.c::run" {
		t.Errorf("dispatch From = %q (want cmds.c::run)", d.From)
	}
}

func TestCFnPtr_DesignatedAndTypedefField(t *testing.T) {
	src := `typedef int (*op_fn)(void);
struct ops { op_fn handler; };
int op_x(void){return 0;}
struct ops base = { .handler = op_x };
int run_op(struct ops *o) { return o->handler(); }
`
	res, err := NewCExtractor().Extract("ops.c", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if r := fnPtrReg(res.Edges, "ops", "handler"); r == nil {
		t.Errorf("designated registration .handler = op_x not captured")
	}
	if fnPtrDisp(res.Edges, "ops", "handler") == nil {
		t.Errorf("dispatch o->handler() not stamped (typedef'd fn-pointer field)")
	}
}

func TestCFnPtr_FieldCopyCaptured(t *testing.T) {
	src := `typedef int (*h_fn)(void);
struct a { h_fn h; };
struct b { h_fn h; };
void wire(struct a *x, struct b *y) { x->h = y->h; }
`
	res, err := NewCExtractor().Extract("wire.c", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	var copyEdge *graph.Edge
	for _, e := range res.Edges {
		if e.Meta != nil {
			if cf, _ := e.Meta["fnptr_copy_field"].(string); cf == "h" {
				copyEdge = e
			}
		}
	}
	if copyEdge == nil {
		t.Fatalf("field-copy x->h = y->h not captured")
	}
	if st, _ := copyEdge.Meta["fnptr_struct"].(string); st != "a" {
		t.Errorf("copy target struct = %q (want a)", st)
	}
	if cs, _ := copyEdge.Meta["fnptr_copy_struct"].(string); cs != "b" {
		t.Errorf("copy source struct = %q (want b)", cs)
	}
}

func TestCppFnPtr_StructDispatch(t *testing.T) {
	// The shared pass also runs for C++ structs.
	src := `struct Ops { int (*run)(int); };
int impl(int x){return x;}
static struct Ops table = { impl };
int dispatch(struct Ops *o) { return o->run(1); }
`
	res, err := NewCppExtractor().Extract("ops.cpp", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if fnPtrRegFn(res.Edges, "impl") == nil {
		t.Errorf("C++ struct fn-pointer registration not captured")
	}
	if fnPtrDisp(res.Edges, "Ops", "run") == nil {
		t.Errorf("C++ dispatch o->run() not stamped")
	}
}

// A member call through a struct declared in a header has no struct body in
// the caller's file; the receiver's type and the member name are the slot.
func TestCFnPtr_StructDeclaredInHeader(t *testing.T) {
	src := `#include "ops.h"
struct ops table[2];
int by_pointer(struct ops *p) { return p->open(1); }
int by_value(void) { struct ops o; return o.close(1); }
int by_index(int i) { return table[i].read(1); }
int by_typedef(ops_t *p) { return p->write(1); }
`
	res, err := NewCExtractor().Extract("use.c", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []struct{ st, field, from string }{
		{"ops", "open", "use.c::by_pointer"},
		{"ops", "close", "use.c::by_value"},
		{"ops", "read", "use.c::by_index"},
		{"ops_t", "write", "use.c::by_typedef"},
	} {
		d := fnPtrDisp(res.Edges, want.st, want.field)
		if d == nil {
			t.Errorf("no dispatch for %s.%s", want.st, want.field)
			continue
		}
		if d.From != want.from {
			t.Errorf("%s.%s dispatched from %q, want %q", want.st, want.field, d.From, want.from)
		}
	}
}

func TestCFnPtr_TypedefStructReceiver(t *testing.T) {
	src := `typedef struct { int (*run)(int); int count; } plain_t;
typedef struct tagged { int (*go)(int); } tagged_t;
int impl(int x) { return x; }
static plain_t plain = { impl };
static struct tagged first = { .go = impl };
int call_plain(plain_t *p) { return p->run(1); }
int call_tagged(tagged_t *p) { return p->go(1); }
`
	res, err := NewCExtractor().Extract("t.c", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	// A typedef name and the tag it stands for share one slot.
	for _, slot := range [][2]string{{"plain_t", "run"}, {"tagged", "go"}} {
		if fnPtrReg(res.Edges, slot[0], slot[1]) == nil {
			t.Errorf("no registration for %s.%s", slot[0], slot[1])
		}
		if fnPtrDisp(res.Edges, slot[0], slot[1]) == nil {
			t.Errorf("no dispatch for %s.%s", slot[0], slot[1])
		}
	}
}

// Without the struct's body only a function of this file proves that a field
// holds a function pointer, and only a plain variable has a known type.
func TestCFnPtr_HeaderStructGuesses(t *testing.T) {
	src := `#include "ops.h"
int impl(int x) { return x; }
void set(struct ops *p, int limit) { p->size = limit; p->run = impl; }
int nested(struct ops *p) { return p->inner->go(1); }
`
	res, err := NewCExtractor().Extract("g.c", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if fnPtrReg(res.Edges, "ops", "run") == nil {
		t.Error("p->run = impl not registered")
	}
	if fnPtrReg(res.Edges, "ops", "size") != nil {
		t.Error("p->size = limit registered as a function")
	}
	if fnPtrDisp(res.Edges, "ops", "go") != nil {
		t.Error("p->inner->go() attributed to the type of p")
	}
}

// Two functions often use one parameter name for different struct types.
func TestCFnPtr_ReceiverTypeIsPerFunction(t *testing.T) {
	src := `#include "ops.h"
int one(struct a *p) { return p->run(1); }
int two(struct b *p) { return p->run(1); }
`
	res, err := NewCExtractor().Extract("s.c", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	for st, from := range map[string]string{"a": "s.c::one", "b": "s.c::two"} {
		if d := fnPtrDisp(res.Edges, st, "run"); d == nil || d.From != from {
			t.Errorf("%s.run dispatch = %v, want one from %s", st, d, from)
		}
	}
}

// A C++ member call may be a method call, so it needs the struct's body.
func TestCppFnPtr_HeaderStructIsNotADispatch(t *testing.T) {
	src := `#include "ops.h"
int use(struct Ops *o) { return o->run(1); }
`
	res, err := NewCppExtractor().Extract("use.cpp", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if fnPtrDisp(res.Edges, "Ops", "run") != nil {
		t.Error("o->run() stamped as a function-pointer dispatch")
	}
}

// A field typed by a function-pointer typedef from a header can't be told from
// data by its declaration, but calling it shows what it is.
func TestCFnPtr_FieldTypedefInHeader(t *testing.T) {
	src := `#include "cb.h"
struct job { int id; cb_t done; cb_t fail; };
int on_done(int x) { return x; }
int on_fail(int x) { return x; }
static struct job job = { 1, on_done };
void set(struct job *j, int id) { j->fail = on_fail; j->id = id; }
int finish(struct job *j) { return j->done(1); }
`
	res, err := NewCExtractor().Extract("job.c", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if fnPtrReg(res.Edges, "job", "done") == nil {
		t.Error("positional initializer of job.done not registered")
	}
	if fnPtrReg(res.Edges, "job", "fail") == nil {
		t.Error("j->fail = on_fail not registered")
	}
	if fnPtrReg(res.Edges, "job", "id") != nil {
		t.Error("job.id registered as a function")
	}
	if fnPtrDisp(res.Edges, "job", "done") == nil {
		t.Error("j->done() not captured")
	}
}

// A method declaration looks like a function-pointer field to the parser, so
// a C++ method call must stay an ordinary member call however its receiver is
// spelled.
func TestCppFnPtr_MethodCallIsNotADispatch(t *testing.T) {
	src := `struct Widget { void draw(); };
typedef struct Panel { void paint(); } PanelT;
typedef struct { void show(); } Sheet;
void use(Widget *w, PanelT *p, Sheet *s) { w->draw(); p->paint(); s->show(); }
void tagged(struct Widget *w) { w->draw(); }
`
	res, err := NewCppExtractor().Extract("w.cpp", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	member := 0
	for _, e := range res.Edges {
		if e.Kind != graph.EdgeCalls {
			continue
		}
		if v, _ := e.Meta["via"].(string); v == "fn-pointer-dispatch" {
			t.Errorf("method call to %s stamped as a function-pointer dispatch", e.To)
			continue
		}
		member++
	}
	if member != 4 {
		t.Errorf("got %d member calls, want 4", member)
	}
}
