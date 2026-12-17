package languages

import (
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// A member access whose receiver names a field, property or
// primary-constructor parameter of the enclosing type carries that
// member's declared type as receiver_type. A stamped read binds at high
// confidence, so most of these tests pin where the stamp must NOT appear:
// a name the member itself may introduce, a member the file cannot see, a
// type declared twice, a file the parser does not see whole.
//
// Fixtures name the enclosing type's member type Ctx and every competing
// type Other, so a row that binds to the wrong declaration names the wrong
// type. Every case compares the complete set of read and write edges of
// its source, with their lines, so a stray edge or a moved one fails too;
// the `reads db S` rows are the field's own reads, which this step does
// not touch.

// memberAccessRows renders every read and write edge as a sorted
// "<caller>:<line> <kind> <member> <receiver_type, or - when unstamped>"
// row. Whatever else an edge carries - another meta key, a confidence, an
// origin, a foreign file - is appended, so an edge that moved in any other
// way fails the comparison.
func memberAccessRows(edges []*graph.Edge, file string) string {
	callerFile := file
	if strings.HasSuffix(file, ".razor") || strings.HasSuffix(file, ".cshtml") {
		callerFile += "#code"
	}
	var rows []string
	for _, ed := range edges {
		if ed.Kind != graph.EdgeReads && ed.Kind != graph.EdgeWrites {
			continue
		}
		member, ok := strings.CutPrefix(ed.To, "unresolved::*.")
		if !ok {
			member = fmt.Sprintf("unexpected target %q", ed.To)
		}
		stamp := "-"
		var extra []string
		for k, v := range ed.Meta {
			if s, isString := v.(string); k == "receiver_type" && isString {
				stamp = s
				continue
			}
			extra = append(extra, fmt.Sprintf(" +%s=%v", k, v))
		}
		sort.Strings(extra)
		caller, ok := strings.CutPrefix(ed.From, callerFile+"::")
		if !ok {
			caller = fmt.Sprintf("unexpected caller %q", ed.From)
		}
		row := fmt.Sprintf("%s:%d %s %s %s", caller, ed.Line, ed.Kind, member, stamp) +
			strings.Join(extra, "")
		if ed.FilePath != file || ed.Confidence != 0 || ed.Origin != "" {
			row += fmt.Sprintf(" +file=%s confidence=%v origin=%s", ed.FilePath, ed.Confidence, ed.Origin)
		}
		rows = append(rows, row)
	}
	sort.Strings(rows)
	return strings.Join(rows, "; ")
}

// memberReceiverCase is one inline source and the access rows it must yield.
type memberReceiverCase struct {
	name string
	src  string
	want string
}

// runMemberReceiverCases extracts each case as Svc.cs and compares its
// access rows.
func runMemberReceiverCases(t *testing.T, cases []memberReceiverCase) {
	t.Helper()
	runMemberReceiverCasesIn(t, "Svc.cs", NewCSharpExtractor(), cases)
}

func runMemberReceiverCasesIn(t *testing.T, file string, extractor parser.Extractor, cases []memberReceiverCase) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			result, err := extractor.Extract(file, []byte(c.src))
			require.NoError(t, err)
			got := memberAccessRows(result.Edges, file)
			assert.Equal(t, c.want, got, "source:\n%s", c.src)
		})
	}
}

// Spellings the language reads as the letter d and as nothing at all: a
// Unicode escape, and a zero-width joiner written as an escape and as the
// character itself.
const (
	csharpEscapedD   = `\` + `u0064`
	csharpEscapedZWJ = `\` + `u200D`
)

var (
	csharpLiteralZWJ = string(rune(0x200D))
	csharpBOM        = string(rune(0xFEFF))
	// Line breaks and a space the language knows and the grammar may not.
	csharpLineSeparator = string(rune(0x2028))
	csharpNextLine      = string(rune(0x85))
	csharpNoBreakSpace  = string(rune(0xA0))
)

const memberReceiverInjectedContext = `namespace App {
public class Order { }
public class AppDbContext { public DbSet<Order> Orders { get; set; } }
public class OrderService {
    private readonly AppDbContext _db;
    public OrderService(AppDbContext db) { _db = db; }
    public Order Find(int id) => _db.Orders.Find(id);
    public void Save() { _db.SaveChanges(); }
    public int Count() {
        return _db
            .Orders
            .Count();
    }
}
}
`

// The injected-context shape: a method reads a property of the context it
// holds in a field. The chained read carries the field's type on the line
// where the expression starts. Field reads and calls have separate edges.
func TestCSharpExtractor_MemberReceiver_FieldReceiver(t *testing.T) {
	runMemberReceiverCases(t, []memberReceiverCase{
		{"injected context", memberReceiverInjectedContext,
			"OrderService.<init>:6 writes _db OrderService; OrderService.Count:10 reads Orders AppDbContext; OrderService.Count:10 reads _db OrderService; OrderService.Find:7 reads Orders AppDbContext; OrderService.Find:7 reads _db OrderService; OrderService.Save:8 reads _db OrderService"},
		{"outermost, conditional, repeated and assigned sites, static or not", `class S {
    Ctx _db; static Ctx s_db; static Ctx Shared { get; set; }
    object Outer() { var q = _db.Orders; return q; }
    object Cond() {
        return _db?.Orders;
    }
    void Assign(object x) { _db.Orders = x; }
    void Twice() {
        var a = _db.Orders;
        var b = _db.Orders;
    }
    static object Stat() => s_db.Orders;
    object Inst() => s_db.Orders;
    static object Prop() => Shared.Orders;
}`,
			"S.Assign:7 reads _db S; S.Assign:7 writes Orders Ctx; S.Cond:5 reads Orders Ctx; S.Cond:5 reads _db S; S.Inst:13 reads Orders Ctx; S.Inst:13 reads s_db S; S.Outer:3 reads Orders Ctx; S.Outer:3 reads _db S; S.Prop:14 reads Orders Ctx; S.Prop:14 reads Shared S; S.Stat:12 reads Orders Ctx; S.Stat:12 reads s_db S; S.Twice:10 reads Orders Ctx; S.Twice:10 reads _db S; S.Twice:9 reads Orders Ctx; S.Twice:9 reads _db S"},
	})

	// Call edges keep their receiver spelling and gain no type from the
	// member step.
	result, err := NewCSharpExtractor().Extract("Svc.cs", []byte(memberReceiverInjectedContext))
	require.NoError(t, err)
	for method, receiver := range map[string]string{"Find": "_db.Orders", "SaveChanges": "_db"} {
		var calls []*graph.Edge
		for _, ed := range edgesOfKind(result.Edges, graph.EdgeCalls) {
			if ed.To == "unresolved::*."+method {
				calls = append(calls, ed)
			}
		}
		require.Len(t, calls, 1, method)
		assert.Equal(t, receiver, calls[0].Meta["receiver_name"], method)
		assert.NotContains(t, calls[0].Meta, "receiver_type", method)
		assert.Equal(t, true, calls[0].Meta["member_call"], method)
	}
}

// Which declarations of the enclosing type give a receiver its type: a
// field, constant, property or positional record property declared once.
// A method, an event or a second declaration of the name gives none, and
// an explicit interface implementation is no simple name at all.
func TestCSharpExtractor_MemberReceiver_MemberKinds(t *testing.T) {
	runMemberReceiverCases(t, []memberReceiverCase{
		{"auto property, expression-bodied property, positional record property",
			`class S { Ctx Auto { get; } Ctx Body => null; object A() => Auto.Orders; object B() => Body.Orders; }
record R(Ctx P) { object M() => P.Orders; }`,
			"R.M:2 reads Orders Ctx; R.M:2 reads P R; S.A:1 reads Auto S; S.A:1 reads Orders Ctx; S.B:1 reads Body S; S.B:1 reads Orders Ctx"},
		{"constant", `class S { const Ctx db = null; object M() => db?.Orders; }`,
			"S.M:1 reads Orders Ctx"},
		{"second declarator of a field", `class S { Ctx a, b; object M() => b.Orders; }`,
			"S.M:1 reads Orders Ctx; S.M:1 reads b S"},
		{"interface default member", `interface IS { Ctx Db { get; } object M() => Db.Orders; }`,
			"IS.M:1 reads Db IS; IS.M:1 reads Orders Ctx"},
		{"nested type's own member, not the outer type's", `class O { Other db; class S { Ctx db; object M() => db.Orders; } }`,
			"S.M:1 reads Orders Ctx; S.M:1 reads db S"},
		{"flattened params record parameter", `record S(params List<int> xs) { int M() => xs.Count; }`,
			"S.M:1 reads Count List"},
		{"record parameter redeclared as a member", `record R(Ctx P) { public Other P { get; } = P; object M() => P.Orders; }`,
			"R.M:1 reads Orders -; R.M:1 reads P R"},
		{"two declarations", `class S { Ctx db; Ctx db; object M() => db.Orders; }`,
			"S.M:1 reads Orders -; S.M:1 reads db S"},
		{"method beside a type of its name", `class Other { } class S { Ctx Other() => null; object M() => Other.Orders; }`,
			"S.M:1 reads Orders -"},
		{"field-like event", `class Other { } class S { event Handler Other; object M() => Other.Orders; }`,
			"S.M:1 reads Orders -"},
		{"event with accessors", `class Other { } class S { event Handler Other { add { } remove { } } object M() => Other.Orders; }`,
			"S.M:1 reads Orders -; S.M:1 reads Other S"},
		{"explicit interface property beside a field", `class S : IHas { Ctx db; Other IHas.db => null; object M() => db.Orders; }`,
			"S.M:1 reads Orders Ctx; S.M:1 reads db S"},
		{"explicit interface method beside a field", `class S : IHas { Ctx db; void IHas.db() { } object M() => db.Orders; }`,
			"S.M:1 reads Orders Ctx; S.M:1 reads db S"},
		{"explicit interface event beside a field", `class S : IHas { Ctx db; event Handler IHas.db { add { } remove { } } object M() => db.Orders; }`,
			"S.M:1 reads Orders Ctx; S.M:1 reads db S"},
		{"explicit interface property alone", `class S : IHas { Other IHas.db => null; object M() => db.Orders; }`,
			"S.M:1 reads Orders -; S.M:1 reads db S"},
		{"positional record struct property", `record struct R(Ctx Db) { object M() => Db.Orders; }`,
			"R.M:1 reads Db R; R.M:1 reads Orders Ctx"},
	})
}

// `this.N` is typed from the member alone: a local of the same name does
// not hide it, and a method's type parameter does not rename the member's
// type. Where the member gives no type, and for `base.N`, the site keeps
// what it had.
func TestCSharpExtractor_MemberReceiver_ThisMember(t *testing.T) {
	runMemberReceiverCases(t, []memberReceiverCase{
		{"this-qualified own member, a live local notwithstanding", `class S { Ctx _db; Ctx db;
    object Q() { return this._db.Orders; }
    object L() { Other db = null; return this.db.Orders; }
    int C() { return this._db.Orders.Count(); }
}`,
			"S.C:4 reads Orders Ctx; S.C:4 reads _db S; S.L:3 reads Orders Ctx; S.L:3 reads db S; S.Q:2 reads Orders Ctx; S.Q:2 reads _db S"},
		{"this-qualified verbatim member name", `class S { Ctx db; object M() => this.@db.Orders; }`,
			"S.M:1 reads @db S; S.M:1 reads Orders Ctx"},
		{"this-qualified member whose type declines", `class S { string _s; object M() => this._s.Orders; }`,
			"S.M:1 reads Orders -; S.M:1 reads _s S"},
		{"generic name after this", `class S { Ctx Get; object M() => this.Get<int>.Orders; }`,
			"S.M:1 reads Get S; S.M:1 reads Orders -"},
		{"this-qualified member in a method with a type parameter of its type's name", `class S { Ctx db; object M<Ctx>() => this.db.Orders; }`,
			"S.M:1 reads Orders Ctx; S.M:1 reads db S"},
		{"base.N and an inherited this.N", `class B { protected Ctx _x; }
class S : B { Ctx _db;
    object V() { return base._x.Orders; }
    object O() { return base._db.Orders; }
    object I() { return this._x.Orders; }
}`,
			"S.I:5 reads Orders -; S.I:5 reads _x S; S.O:4 reads Orders -; S.O:4 reads _db B; S.V:3 reads Orders -; S.V:3 reads _x B"},
	})
}

// Outside initializers a primary-constructor parameter types the receiver
// only where no member can hide it: the type is not partial, declares no
// nested type of that name, and is a struct or a class without a base
// list. One file cannot prove a class's base to be an interface - the
// name may be another namespace's, or of another arity - so any base
// refuses.
func TestCSharpExtractor_MemberReceiver_PrimaryConstructor(t *testing.T) {
	runMemberReceiverCases(t, []memberReceiverCase{
		{"primary parameter of a class", `class S(Ctx db) { object M() => db.Orders; }`,
			"S.M:1 reads Orders Ctx"},
		{"primary parameter of a struct", `struct S(Ctx db) { object M() => db.Orders; }`,
			"S.M:1 reads Orders Ctx"},
		{"flattened params primary parameter", `class S(params List<int> xs) { int M() => xs.Count; }`,
			"S.M:1 reads Count List"},
		{"struct with interface bases", `struct S(Ctx db) : IPrimary, System.IDisposable { object M() => db.Orders; }`,
			"S.M:1 reads Orders Ctx"},
		{"class with an interface the file declares", `interface IPrimary { } class S(Ctx db) : IPrimary { object M() => db.Orders; }`,
			"S.M:1 reads Orders -"},
		{"class with a base class", `class S(Ctx db) : Root { object M() => db.Orders; }`,
			"S.M:1 reads Orders -"},
		{"class whose base is named like an interface of another namespace",
			`namespace Decoy { interface Exception { } } class S(Ctx Message) : Exception { object M() => Message.Orders; }`,
			"S.M:1 reads Orders -"},
		{"class whose base is named like a generic interface of the file", `interface Parent<T> { } class S(Ctx db) : Parent { object M() => db.Orders; }`,
			"S.M:1 reads Orders -"},
		{"partial class", `partial class S(Ctx db) { object M() => db.Orders; }`,
			"S.M:1 reads Orders -"},
		{"partial struct", `partial struct S(Ctx db) { object M() => db.Orders; }`,
			"S.M:1 reads Orders -"},
		{"outer type's parameter from a nested type", `class O(Ctx db) { class S { object M() => db.Orders; } }`,
			"S.M:1 reads Orders -"},
		{"primary parameter whose type declines", `class S(string db) { object M() => db.Orders; }`,
			"S.M:1 reads Orders -"},
		{"primary parameter typed by a using alias", `using Ctx = Data.Real;
class S(Ctx db) { object M() => db.Orders; object F = db.Orders; }`,
			"S.F:2 reads Orders -; S.M:2 reads Orders -"},
		{"nested type of the parameter's name: the type in a method, the parameter in an initializer",
			`class S(Ctx Db) { class Db { } object M() => Db.Orders; object F = Db.Orders; }`,
			"S.F:1 reads Orders Ctx; S.M:1 reads Orders Db"},
	})
}

// Inside a field or property initializer a primary-constructor parameter
// hides a member of the same name; accessor bodies, expression bodies and
// methods see the member. The winner's type is final: when it declines,
// the other declaration is not consulted.
func TestCSharpExtractor_MemberReceiver_Initializer(t *testing.T) {
	runMemberReceiverCases(t, []memberReceiverCase{
		{"parameter in initializers, member elsewhere", `class S(Ctx db, string s) {
    readonly Other db = null;
    readonly Other s = null;
    object _f = db.Orders;
    object P { get; } = db.Orders;
    Func<object> _l = () => db.Orders;
    Func<object> _ll = () => { var x = db.Orders; return x; };
    Func<Third, object> _lp = db => db.Orders;
    event Func<object> Fired = () => db.Orders;
    object _str = s.Orders;
    object G { get { return db.Orders; } }
    object E => db.Orders;
    object M() => db.Orders;
    object L() { var x = db.Orders; return x; }
}`,
			"S.E:12 reads Orders Other; S.E:12 reads db S; S.G:11 reads Orders Other; S.G:11 reads db S; S.L:14 reads Orders Other; S.L:14 reads db S; S.M:13 reads Orders Other; S.M:13 reads db S; S.P:5 reads Orders Ctx; S.P:5 reads db S; S._f:4 reads Orders Ctx; S._f:4 reads db S; S._l:6 reads Orders Ctx; S._l:6 reads db S; S._ll:7 reads Orders Ctx; S._ll:7 reads db S; S._lp:8 reads Orders -; S._str:10 reads Orders -; S._str:10 reads s S"},
		{"comment before initializer", `class S(Param db) { Field db = new(); int x /*units*/ = db.Orders; }`,
			"S.x:1 reads Orders Param; S.x:1 reads db S"},
		{"member that declines outside an initializer", `class S(Ctx db) { readonly string db = ""; object M() => db.Orders; }`,
			"S.M:1 reads Orders -; S.M:1 reads db S"},
		{"flattened params array parameter beside a field", `class S(params int[] db) { Ctx db; int a = db.Length; }`,
			"S.a:1 reads Length -; S.a:1 reads db S"},
		{"flattened params parameter beside a field", `class S(params List<int> db) { static Ctx db; int a = db.Count; int M() => db.Count; }`,
			"S.M:1 reads Count Ctx; S.M:1 reads db S; S.a:1 reads Count List; S.a:1 reads db S"},
		{"parameter named field in a property initializer", `class S(Ctx field) {
    object P { get; } = field.Orders;
    object F = field.Orders;
}`,
			"S.F:3 reads Orders Ctx; S.P:2 reads Orders Ctx"},
		{"static field named field in a property initializer", `class S { static Ctx field; object P { get; } = field.Orders; }`,
			"S.P:1 reads Orders Ctx; S.P:1 reads field S"},
		// A fixed-size buffer's size is no initializer: there is no `=`.
		{"fixed-size buffer after a comment", `unsafe struct S(Other db) { static Ctx db; public fixed int data /*x*/ [nameof(db.Orders) == "Orders" ? 1 : 2]; }`,
			"S.data:1 reads Orders Ctx; S.data:1 reads db S"},
	})
}

// TestCSharpExtractor_MemberReceiver_InitializerSites checks sites that can emit no access edge.
func TestCSharpExtractor_MemberReceiver_InitializerSites(t *testing.T) {
	for _, tc := range []struct {
		name, src string
		want      []bool
	}{
		{"event field initializer", `class S(Ctx db) { event Func<object> Fired = () => db.Orders; object F = db.Orders; object M() => db.Orders; }`,
			[]bool{true, true, false}},
		{"fixed buffer size", `unsafe struct S(Other db) { static Ctx db; fixed int a[db.Length]; fixed int b /*x*/ [db.Length]; int c = db.Length, d[db.Length]; }`,
			[]bool{false, false, true, false}},
		// The grammar accepts both a size and an initializer on one declarator.
		{"size before initializer", `unsafe struct S(Other db) { static Ctx db; fixed int a[db.Length] = db.Length; }`,
			[]bool{false, true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree, err := parser.ParseFile([]byte(tc.src), NewCSharpExtractor().lang)
			require.NoError(t, err)
			defer tree.Close()
			var got []bool
			walkNodes(tree.RootNode(), func(n *sitter.Node) {
				if n.Type() == "member_access_expression" {
					got = append(got, csharpInMemberInitializer(n.ChildByFieldName("expression")))
				}
			})
			assert.Equal(t, tc.want, got)
		})
	}
}

// A name the member itself may introduce is never typed from the enclosing
// type: every binding form leaves the site with the evidence it had, and
// so does syntax the step cannot classify. The member is read as a whole,
// so a binding blocks the name before and after its own scope too. Names
// are compared as the language compares them: verbatim prefix and escapes
// resolved, contextual keywords counted as the identifiers they are.
func TestCSharpExtractor_MemberReceiver_Shadowing(t *testing.T) {
	runMemberReceiverCases(t, []memberReceiverCase{
		{"typed local keeps its own type", `class S { Ctx db; object M() { Other db = null; return db.Orders; } }`,
			"S.M:1 reads Orders Other"},
		{"var local keeps its own type", `class S { Ctx db; object M() { var db = new Other(); return db.Orders; } }`,
			"S.M:1 reads Orders Other"},
		{"builtin local", `class S { Ctx db; object M() { string db = ""; return db.Orders; } }`,
			"S.M:1 reads Orders -"},
		{"parameter", `class S { Ctx db; object M(Other db) { return db.Orders; } }`,
			"S.M:1 reads Orders -"},
		{"lambda parameter", `class S { Ctx db; object M() { return (Func<Other, object>)(db => (db.Orders,
    this.db.Orders)); } }`,
			"S.M:1 reads Orders -; S.M:2 reads Orders Ctx; S.M:2 reads db S"},
		{"anonymous method parameter", `class S { Ctx db; object M() { return (Func<Other, object>)delegate(Other db) { return db.Orders; }; } }`,
			"S.M:1 reads Orders -"},
		{"local function parameter", `class S { Ctx db; object M() { object F(Other db) => db.Orders; return F(null); } }`,
			"S.M:1 reads Orders -"},
		{"foreach variable", `class S { Ctx db; void M(Other[] xs) { foreach (Other db in xs) { Use(db.Orders); } } }`,
			"S.M:1 reads Orders -"},
		{"explicit receiver in foreach", `class db { public static int Orders; } class S { Ctx db; int M(Other[] xs) { foreach (Other db in xs) { return this.db.Orders; } return 0; } }`,
			"S.M:1 reads Orders Ctx; S.M:1 reads db S"},
		{"conditional access with a shadowing parameter", `class S { Ctx db; Ctx other; int N() => other.Count; (int?, int?) M(Other db) => (db?.Orders,
    this.db?.Orders); }`,
			"S.M:1 reads Orders -; S.M:2 reads Orders Ctx; S.M:2 reads db S; S.N:1 reads Count Ctx; S.N:1 reads other S"},
		{"pattern variable", `class S { Ctx db; object M(object o) { if (o is Other db) { return (db.Orders,
    this.db.Orders); } return null; } }`,
			"S.M:1 reads Orders -; S.M:2 reads Orders Ctx; S.M:2 reads db S"},
		{"catch variable", `class S { Ctx db; void M() { try { } catch (Other db) { Use(db.Orders); } } }`,
			"S.M:1 reads Orders -"},
		{"out variable", `class S { Ctx db; object M() { Make(out Other db); return db.Orders; } }`,
			"S.M:1 reads Orders -"},
		{"verbatim local", `class S { Ctx db; object M() { Other @db = null; return db.Orders; } }`,
			"S.M:1 reads Orders -; S.M:1 reads db S"},
		{"verbatim parameter", `class S { Ctx db; object M(Other @db) { return db.Orders; } }`,
			"S.M:1 reads Orders -; S.M:1 reads db S"},
		{"verbatim pattern variable", `class S { Ctx db; object M(object o) { if (o is Other @db) { return db.Orders; } return null; } }`,
			"S.M:1 reads Orders -; S.M:1 reads db S"},
		{"verbatim foreach variable", `class S { Ctx db; void M(Other[] xs) { foreach (var @db in xs) { Use(db.Orders); } } }`,
			"S.M:1 reads Orders -; S.M:1 reads db S"},
		{"verbatim lambda parameter", `class S { Ctx db; object M(Other[] xs) => xs.Select(@db => db.Orders); }`,
			"S.M:1 reads Orders -; S.M:1 reads db S"},
		{"plain local used verbatim", `class S { Ctx db; object M() { var db = Make(); return @db.Orders; } }`,
			"S.M:1 reads Orders -"},
		{"escaped local", "class S { Ctx db; object M() { var " + csharpEscapedD + "b = Make(); return db.Orders; } }",
			"S.M:1 reads Orders -; S.M:1 reads db S"},
		{"plain local used escaped", "class S { Ctx db; object M() { var db = Make(); return " + csharpEscapedD + "b.Orders; } }",
			"S.M:1 reads Orders -"},
		{"query continuation variable", `class S { Ctx db; object M(Other[] xs) => from x in xs select x into db select db.Orders; }`,
			"S.M:1 reads Orders -"},
		{"group continuation variable", `class S { Ctx db; object M(Other[] xs) => from x in xs group x by x into db select db.Orders; }`,
			"S.M:1 reads Orders -"},
		// A label does not hide the member, but it is no listed plain use:
		// the reading refuses what it cannot classify.
		{"label of the member's name", `class S { Ctx db; object M() { db: return db.Orders; } }`,
			"S.M:1 reads Orders -; S.M:1 reads db S"},
		{"typed join range variable", `class S { Ctx db; object M(Other[] xs) => from y in xs join Other db in xs on y.Id equals db.Orders select db.Orders; }`,
			"S.M:1 reads Id -; S.M:1 reads Orders -; S.M:1 reads Orders -; S.M:1 reads db S"},
		{"fixed declarator", `class S { Ctx db; unsafe object M(Other[] a) { fixed (Other* db = a) { return db->Orders; } } }`,
			"S.M:1 reads Orders -; S.M:1 reads db S"},
		{"out variable in a lock expression", `class S { Ctx db; object M() { lock (Get(out var db)) { } return db.Orders; } }`,
			"S.M:1 reads Orders -; S.M:1 reads db S"},
		{"out variable in a query source", `class S { Ctx db; object M() { var q = from x in Get(out var db) select x; return db.Orders; } }`,
			"S.M:1 reads Orders -; S.M:1 reads db S"},
		{"local whose block has ended", `class S { Ctx db; object M() { { var db = Make(); Use(db); } return db.Orders; } }`,
			"S.M:1 reads Orders -; S.M:1 reads db S"},
		{"local declared after the site", `class S { Ctx db; object M() { Use(db.Orders); var db = Make(); return db; } }`,
			"S.M:1 reads Orders -"},
		// The old ladder answers here with the function's last typed local
		// of that name. That is not the parameter's type, and it is not
		// this step's to correct - but it must not become the member's.
		{"lambda parameter over a typed local",
			`class S { Ctx db; object M(bool c) { if (c) { Other db = null; return (Func<Fourth, object>)(db => db.Orders); } else { Third db = null; return db; } } }`,
			"S.M:1 reads Orders Third"},
		{"params in a local function", `class S { Ctx db; int M() { int F(params Other[] db) => db.Length; return F(); } }`,
			"S.M:1 reads Length -; S.M:1 reads db S"},
		{"params in a static lambda", `class S { Ctx db; object M() { var f = static (params Other[] db) => db.Length; return f; } }`,
			"S.M:1 reads Length -; S.M:1 reads db S"},
		// A deconstructing foreach binds its variables in the body only: the
		// type named in its collection keeps the type-name stamp it had.
		{"type name in a deconstructing foreach's collection",
			`class Catalog { } class S { void M() { foreach ((Other Catalog, int n) in Catalog.Pairs) { } } }`,
			"S.M:1 reads Pairs Catalog"},
		// A positional var pattern can parse as an invocation, a recursive
		// pattern with a positional clause, or a declaration.
		{"positional var pattern", `class S { Ctx db; Ctx other; int M(object p) { if (p is var (db, n)) return db.Orders + other.Count; return 0; } }`,
			"S.M:1 reads Count Ctx; S.M:1 reads Orders -; S.M:1 reads other S"},
		{"typed positional sibling", `class S { Ctx db; Ctx other; int M(((Other,int),int) p) => p is (var(db,n), int x) ? db.Orders :
    this.db.Orders + other.Count; }`,
			"S.M:1 reads Orders -; S.M:2 reads Count Ctx; S.M:2 reads Orders Ctx; S.M:2 reads db S; S.M:2 reads other S"},
		{"pattern variable named and", `class S { Ctx and; int M(object o) => o is Other and is true ? and.Orders :
    this.and.Orders; }`, "S.M:1 reads Orders -; S.M:1 reads and S; S.M:2 reads Orders Ctx; S.M:2 reads and S"},
		{"pattern variable named or", `class S { Ctx or; int M(object o) => o is Other or is true ? or.Orders :
    this.or.Orders; }`, "S.M:1 reads Orders -; S.M:1 reads or S; S.M:2 reads Orders Ctx; S.M:2 reads or S"},
		{"pattern variable named not", `class S { Ctx not; int M(object o) => o is Other not is (true) ? @not.Orders :
    this.not.Orders; }`, "S.M:1 reads Orders -; S.M:2 reads Orders Ctx; S.M:2 reads not S"},
		{"ordinary and", `class S { Ctx and; int M() => and.Orders +
    this.and.Orders; }`, "S.M:1 reads Orders -; S.M:1 reads and S; S.M:2 reads Orders Ctx; S.M:2 reads and S"},
		{"ordinary or", `class S { Ctx or; int M() => or.Orders +
    this.or.Orders; }`, "S.M:1 reads Orders -; S.M:1 reads or S; S.M:2 reads Orders Ctx; S.M:2 reads or S"},
		{"escaped fields", `class S { Ctx and; int M() => @and.Orders + \u0061nd.Orders +
    this.and.Orders; }`, "S.M:1 reads Orders -; S.M:1 reads Orders -; S.M:2 reads Orders Ctx; S.M:2 reads and S"},
		{"verbatim local and", `class S { Ctx and; int M(object o) => o is Other and is (true) ? @and.Orders :
    this.and.Orders; }`, "S.M:1 reads Orders -; S.M:2 reads Orders Ctx; S.M:2 reads and S"},
		{"escaped local and", `class S { Ctx and; int M(object o) => o is Other and is (true) ? \u0061nd.Orders :
    this.and.Orders; }`, "S.M:1 reads Orders -; S.M:2 reads Orders Ctx; S.M:2 reads and S"},
		{"verbatim local or", `class S { Ctx or; int M(object o) => o is Other or is (true) ? @or.Orders :
    this.or.Orders; }`, "S.M:1 reads Orders -; S.M:2 reads Orders Ctx; S.M:2 reads or S"},
		{"field named not", `class S { Ctx not; Ctx other; int M() => not.Orders + other.Count; }`,
			"S.M:1 reads Count Ctx; S.M:1 reads Orders Ctx; S.M:1 reads not S; S.M:1 reads other S"},
		{"positional var pattern in a case label", `class S { Ctx db; Ctx other; int M(object p) { switch (p) { case var (db, n): return db.Orders + other.Count; } return 0; } }`,
			"S.M:1 reads Count Ctx; S.M:1 reads Orders -; S.M:1 reads other S"},
		{"positional var pattern in a switch arm", `class S { Ctx db; Ctx other; int M(object p) => p switch { var (db, n) => db.Orders + other.Count, _ => 0 }; }`,
			"S.M:1 reads Count Ctx; S.M:1 reads Orders -; S.M:1 reads other S"},
		{"positional var pattern after &&", `class S { Ctx db; Ctx other; int M(object p, bool c) { if (c && p is var (db, n)) return db.Orders + other.Count; return 0; } }`,
			"S.M:1 reads Count Ctx; S.M:1 reads Orders -; S.M:1 reads other S"},
		{"positional var pattern in a when clause", `class S { Ctx db; Ctx other; int M(object p) { switch (p) { case Other o when o is var (db, n): return db.Orders + other.Count; } return 0; } }`,
			"S.M:1 reads Count Ctx; S.M:1 reads Orders -; S.M:1 reads other S"},
		{"name nested in a positional var pattern", `class S { Ctx db; Ctx other; int M(object p) { if (p is var (n, (db, m))) return db.Orders + other.Count; return 0; } }`,
			"S.M:1 reads Count Ctx; S.M:1 reads Orders -; S.M:1 reads other S"},
		{"implicit type in parentheses", `class S { Ctx var; Ctx other; int A((Other, int) p) { if (p is (var (var, n))) return var.Orders + other.Count; return 0; } }`,
			"S.A:1 reads Count Ctx; S.A:1 reads Orders -; S.A:1 reads other S; S.A:1 reads var S"},
		{"implicit type in switch arm", `class S { Ctx var; Ctx other; int B((Other, int) p) => p switch { var (var, n) => var.Orders + other.Count }; }`,
			"S.B:1 reads Count Ctx; S.B:1 reads Orders -; S.B:1 reads other S; S.B:1 reads var S"},
		{"implicit type in case label", `class S { Ctx var; Ctx other; int C((Other, int) p) { switch (p) { case var (var, n): return var.Orders + other.Count; } return 0; } }`,
			"S.C:1 reads Count Ctx; S.C:1 reads Orders -; S.C:1 reads other S; S.C:1 reads var S"},
		{"implicit type before and", `class S { Ctx var; Ctx other; int D((Other, int) p) => p is var (var, n) and {} ? var.Orders + other.Count : 0; }`,
			"S.D:1 reads Count Ctx; S.D:1 reads Orders -; S.D:1 reads other S; S.D:1 reads var S"},
		{"predefined type in switch arm", `class S { Ctx @nint; Ctx other; int E((Other, int) p) => p switch { var (nint, n) => @nint.Orders + other.Count }; }`,
			"S.E:1 reads @nint S; S.E:1 reads Count Ctx; S.E:1 reads Orders -; S.E:1 reads other S"},
		{"parenthesized second name", `class S { Ctx db; Ctx other; int F((int, Other) p) { if (p is var (n, (db))) return db.Orders + other.Count; return 0; } }`,
			"S.F:1 reads Count Ctx; S.F:1 reads Orders -; S.F:1 reads other S"},
		{"parenthesized first name", `class S { Ctx db; Ctx other; int G((Other, int) p) { if (p is var ((db), n)) return db.Orders + other.Count; return 0; } }`,
			"S.G:1 reads Count Ctx; S.G:1 reads Orders -; S.G:1 reads other S"},
		{"second name", `class S { Ctx db; Ctx other; int M((int, Other) p) { if (p is var (n, db)) return db.Orders + other.Count; return 0; } }`,
			"S.M:1 reads Count Ctx; S.M:1 reads Orders -; S.M:1 reads other S"},
		{"nested second name", `class S { Ctx db; Ctx other; int M((int, (int, Other)) p) { if (p is var (n, (x, db))) return db.Orders + other.Count; return 0; } }`,
			"S.M:1 reads Count Ctx; S.M:1 reads Orders -; S.M:1 reads other S"},
		{"verbatim designation", `class S { Ctx db; Ctx other; int M((Other, int) p) { if (p is var (@db, n)) return db.Orders + other.Count; return 0; } }`,
			"S.M:1 reads Count Ctx; S.M:1 reads Orders -; S.M:1 reads db S; S.M:1 reads other S"},
		{"escaped nested designation", `class S { Ctx db; Ctx other; int M((int, (int, Other)) p) { if (p is var (n, (x, d\u0062))) return db.Orders + other.Count; return 0; } }`,
			"S.M:1 reads Count Ctx; S.M:1 reads Orders -; S.M:1 reads db S; S.M:1 reads other S"},
		{"nested positional clause", `class S { Ctx var; Ctx other; int M((int, (int, Other)) p) => p is var (n, (x, var)) and {} ? var.Orders + other.Count : 0; }`,
			"S.M:1 reads Count Ctx; S.M:1 reads Orders -; S.M:1 reads other S; S.M:1 reads var S"},
		{"tuple inside positional clause", `class S { Ctx db; Ctx other; int M((int, (int, Other)) p) => p switch { var (var, (n, db)) => db.Orders + other.Count }; int N() => other.Count; }`,
			"S.M:1 reads Count -; S.M:1 reads Orders -; S.M:1 reads db S; S.M:1 reads other S; S.N:1 reads Count Ctx; S.N:1 reads other S"},
		{"designation in property pattern", `class S { Ctx var; Ctx other; int M(Box p) => p is { X: var (var, n) } ? var.Orders + other.Count : 0; }`,
			"S.M:1 reads Count Ctx; S.M:1 reads Orders -; S.M:1 reads other S; S.M:1 reads var S"},
		{"designation in list pattern", `class S { Ctx @nuint; Ctx other; int M((Other, int)[] p) => p is [var (nuint, n)] ? @nuint.Orders + other.Count : 0; }`,
			"S.M:1 reads @nuint S; S.M:1 reads Count Ctx; S.M:1 reads Orders -; S.M:1 reads other S"},
		{"designation in tuple pattern", `class S { Ctx var; Ctx other; int M((int, (Other, int)) p) => p is (1, var (var, n)) ? var.Orders + other.Count : 0; }`,
			"S.M:1 reads Count Ctx; S.M:1 reads Orders -; S.M:1 reads other S; S.M:1 reads var S"},
		{"parenthesized pattern inside positional clause", `class S { Ctx db; Ctx other; int M((int, Other) p) => p switch { var (var, (db)) => db.Orders + other.Count }; }`,
			"S.M:1 reads Count Ctx; S.M:1 reads Orders -; S.M:1 reads db S; S.M:1 reads other S"},
		{"nested declaration designation", `class S { Ctx db; Ctx other; int M(((Other,int),int) p) => p switch { var ((db, n), x) => db.Orders + other.Count }; }`,
			"S.M:1 reads Count Ctx; S.M:1 reads Orders -; S.M:1 reads other S"},
		{"nested var designation", `class S { Ctx db; Ctx other; int M(((Other,int),int) p) => p is var ((db, n), x) and {} ? db.Orders + other.Count : 0; }`,
			"S.M:1 reads Count Ctx; S.M:1 reads Orders -; S.M:1 reads other S"},
		{"unknown designation leaf", `class S { Ctx db; int M(object p) { if (p is var (x, 1)) return db.Orders; return 0; } int N() => db.Orders; }`,
			"S.M:1 reads Orders -; S.M:1 reads db S; S.N:1 reads Orders Ctx; S.N:1 reads db S"},
		{"unknown leaf in switch pattern", `class S { Ctx db; int M(object p) => p switch { var (x, 1) => db.Orders, _ => 0 }; int N() => db.Orders; }`,
			"S.M:1 reads Orders -; S.M:1 reads db S; S.N:1 reads Orders Ctx; S.N:1 reads db S"},
		{"unknown leaf in parenthesized pattern", `class S { Ctx db; int M(object p) => p is (var (x, 1)) ? db.Orders : 0; int N() => db.Orders; }`,
			"S.M:1 reads Orders -; S.M:1 reads db S; S.N:1 reads Orders Ctx; S.N:1 reads db S"},
		{"unknown positional leaf", `class S { Ctx db; int M(object p) => p switch { var (var, 1) => this.db.Orders }; }`,
			"S.M:1 reads Orders Ctx; S.M:1 reads db S"},
		{"discard in declaration", `class S { Ctx db; int M(object p) => p switch { var (x, _) => db.Orders }; }`,
			"S.M:1 reads Orders Ctx; S.M:1 reads db S"},
		{"discard in var pattern", `class S { Ctx db; int M(object p) => p is var (nint, _) and {} ? db.Orders : 0; }`,
			"S.M:1 reads Orders Ctx; S.M:1 reads db S"},
		{"discard in case label", `class S { Ctx db; int M((int,int) p) { switch (p) { case var (n, _): return db.Orders; } } }`,
			"S.M:1 reads Orders Ctx; S.M:1 reads db S"},
		{"discard beside competing type", `class Ctx { public string Orders; } class Db { public static int Orders; } class S { Ctx Db; string M((int,int) p) => p switch { var (_, n) => Db.Orders }; }`,
			"S.M:1 reads Db S; S.M:1 reads Orders Ctx"},
		{"identifier discard beside competing type", `class Ctx { public string Orders; } class _ { public static int Orders; } class S { Ctx _; string M((int,int) p) => p is var (_, n) ? _.Orders : null; }`,
			"S.M:1 reads Orders Ctx"},
		{"verbatim underscore designation", `class S { Ctx _; string M((Other,int) p) => p is var (@_, n) ? _.Orders : null; }`,
			"S.M:1 reads Orders -; S.M:1 reads _ S"},
		{"escaped underscore designation", `class S { Ctx _; string M((Other,int) p) => p is var (\u005f, n) ? _.Orders : null; }`,
			"S.M:1 reads Orders -; S.M:1 reads _ S"},
		{"comments inside designation", `class S { Ctx @db; Ctx other; int M((Other,int) p) { if (p is var ( /*a*/ db /*b*/, n)) return @db.Orders + other.Orders; return 0; } }`,
			"S.M:1 reads @db S; S.M:1 reads Orders -; S.M:1 reads Orders Ctx; S.M:1 reads other S"},
		{"other field beside known leaves", `class S { Ctx db; int M(object p) => p switch { var (var, nint) => db.Orders }; }`,
			"S.M:1 reads Orders Ctx; S.M:1 reads db S"},
		{"repeated parentheses", `class S { Ctx db; Ctx other; int M((int, Other) p) { if (p is var (n, ((db)))) return db.Orders + other.Count; return 0; } }`,
			"S.M:1 reads Count Ctx; S.M:1 reads Orders -; S.M:1 reads other S"},
		{"tuple assignment to field", `class S { Ctx db; int M((Ctx, int) p, int n) { (db, n) = p; return db.Orders; } }`,
			"S.M:1 reads Orders Ctx; S.M:1 reads db S"},
		// Not valid C#, a designation all the same.
		{"implicit type under not", `class S { Ctx var; Ctx other; int M(object p) => p is not (var (var, n)) ? 0 : var.Orders + other.Count; }`,
			"S.M:1 reads Count Ctx; S.M:1 reads Orders -; S.M:1 reads other S; S.M:1 reads var S"},
		{"implicit type before or", `class S { Ctx var; Ctx other; int M(object p) => p is var (var, n) or {} ? var.Orders + other.Count : 0; }`,
			"S.M:1 reads Count Ctx; S.M:1 reads Orders -; S.M:1 reads other S; S.M:1 reads var S"},
		{"negated positional var pattern", `class S { Ctx db; Ctx other; int M(object p) { if (p is not var (db, n)) return 0; return db.Orders + other.Count; } }`,
			"S.M:1 reads Count Ctx; S.M:1 reads Orders -; S.M:1 reads db S; S.M:1 reads other S"},
		{"positional var pattern in an or pattern", `class S { Ctx db; Ctx other; int M(object p) { if (p is null or var (db, n)) return 0; return db.Orders + other.Count; } }`,
			"S.M:1 reads Count Ctx; S.M:1 reads Orders -; S.M:1 reads db S; S.M:1 reads other S"},
		{"call of var beside competing type", `class Ctx { public string Orders; } class Db { public static int Orders; } class S { Ctx Db; int var(int n) => n; string M() { var(1); return Db.Orders; } }`,
			"S.M:1 reads Db S; S.M:1 reads Orders Ctx"},
		{"call of var with literal after is", `class Ctx { public string Orders; } class Db { public static int Orders; } class S { Ctx Db; bool var(object x) => true; string M(int p) { if (p is 0 && var(1)) return Db.Orders; return null; } }`,
			"S.M:1 reads Db S; S.M:1 reads Orders Ctx"},
		{"call of var with field after is", `class Ctx { public string Orders; } class Db { public static int Orders; } class S { Ctx Db; bool var(object x) => true; string M(int p) { if (p is 0 && var(Db)) return Db.Orders; return null; } }`,
			"S.M:1 reads Db S; S.M:1 reads Orders Ctx"},
		{"argument of a call of var", `class S { Ctx db; object M() { Use(var(db, 1)); return db.Orders; } }`,
			"S.M:1 reads Orders Ctx; S.M:1 reads db S"},
		{"call of var in switch result", `class S { Ctx db; int var(int n) => n; int M(int p) => p switch { 0 => var(1), _ => db.Orders }; }`,
			"S.M:1 reads Orders Ctx; S.M:1 reads db S"},
		{"local deconstruction", `class S { Ctx db; object M() { var (db, n) = Make(); return db.Orders; } }`,
			"S.M:1 reads Orders -"},
		{"nested deconstruction", `class S { Ctx db; Ctx other; int M(((Other,int),int) p) { (var (db,n), int m) = p; return db.Orders + other.Count; } }`,
			"S.M:1 reads Count Ctx; S.M:1 reads Orders -; S.M:1 reads db S; S.M:1 reads other S"},
		{"nested deconstruction in foreach", `class S { Ctx db; Ctx other; int M(((Other,int),int)[] ps) { foreach ((var (db,n), int m) in ps) return db.Orders + other.Count +
    this.db.Orders; return 0; } }`,
			"S.M:1 reads Count Ctx; S.M:1 reads Orders -; S.M:1 reads other S; S.M:2 reads Orders Ctx; S.M:2 reads db S"},
		{"tuple inside var target", `class S { Ctx db; Ctx other; int M((((Other,int),int),int) p) { (var((db,n),m), int j) = p; return db.Orders + other.Count +
    this.db.Orders; } }`,
			"S.M:1 reads Count Ctx; S.M:1 reads Orders -; S.M:1 reads db S; S.M:1 reads other S; S.M:2 reads Orders Ctx; S.M:2 reads db S"},
		// A ref-returning method named var also looks like a designation.
		{"ref return with literal", `class S { Ctx Db; int m; ref int var(int i) => ref m; int M() { (var(1), m) = (2, 3); return Db.Orders +
    this.Db.Orders; } }`,
			"S.M:1 reads Db S; S.M:1 reads Orders -; S.M:2 reads Db S; S.M:2 reads Orders Ctx"},
		{"nested deconstruction with verbatim name", `class S { Ctx db; Ctx other; int M((((Other,int),int),int) p) { ((var (@db,n), int m), int k) = p; return db.Orders + other.Count; } }`,
			"S.M:1 reads Count Ctx; S.M:1 reads Orders -; S.M:1 reads db S; S.M:1 reads other S"},
		{"nested deconstruction with escaped name", `class S { Ctx db; Ctx other; int M(((Other,int),int)[] ps) { foreach ((var (d\u0062,n), int m) in ps) return db.Orders + other.Count; return 0; } }`,
			"S.M:1 reads Count Ctx; S.M:1 reads Orders -; S.M:1 reads db S; S.M:1 reads other S"},
		{"call of var in assigned tuple", `class Db { public static int Orders; } class S { Ctx Db; int var(Ctx k) => 1; int M() { (int a, int b) = (var(Db), 2); return Db.Orders; } }`,
			"S.M:1 reads Db S; S.M:1 reads Orders Ctx"},
		{"declaration pattern in a switch arm", `class S { Ctx db; object M(object p) => p switch { Other db => (db.Orders,
    this.db.Orders), _ => null }; }`,
			"S.M:1 reads Orders -; S.M:2 reads Orders Ctx; S.M:2 reads db S"},
		{"declaration pattern in a case label", `class S { Ctx db; object M(object p) { switch (p) { case Other db: return (db.Orders,
    this.db.Orders); } return null; } }`,
			"S.M:1 reads Orders -; S.M:2 reads Orders Ctx; S.M:2 reads db S"},
		{"var in a property pattern", `class S { Ctx db; object M(object p) { if (p is { X: var db }) return (db.Orders,
    this.db.Orders); return null; } }`,
			"S.M:1 reads Orders -; S.M:2 reads Orders Ctx; S.M:2 reads db S"},
		{"var in a list pattern", `class S { Ctx db; object M(object[] p) { if (p is [var db, ..]) return (db.Orders,
    this.db.Orders); return null; } }`,
			"S.M:1 reads Orders -; S.M:2 reads Orders Ctx; S.M:2 reads db S"},
		{"using statement variable", `class S { Ctx db; object M() { using (var db = Make()) { return db.Orders; } } }`,
			"S.M:1 reads Orders -"},
		{"generic using variable", `class S { Ctx db; Ctx other; object M() { using (List<Other> db = Make()) { return (db.Orders, other.Count); } } }`,
			"S.M:1 reads Count Ctx; S.M:1 reads Orders -; S.M:1 reads other S"},
		{"qualified generic using variable", `class S { Ctx db; Ctx other; object M() { using (A.B<Other> db = Make()) { return (db.Orders, other.Count); } } }`,
			"S.M:1 reads Count Ctx; S.M:1 reads Orders -; S.M:1 reads other S"},
		{"for loop variable", `class S { Ctx db; void M() { for (var db = Make(); db != null; db = null) { Use(db.Orders); } } }`,
			"S.M:1 reads Orders -"},
		{"generic for loop variable", `class S { Ctx db; Ctx other; void M() { for (List<Other> db = Make(); db != null; db = null) Use(db.Orders, other.Count); } }`,
			"S.M:1 reads Count Ctx; S.M:1 reads Orders -; S.M:1 reads other S"},
		{"pointer for loop variable", `unsafe class S { Ctx db; Ctx other; void M(Other* p) { for (Other* db = p; db != null; db++) Use(db->Orders, other.Count); } }`,
			"S.M:1 reads Count Ctx; S.M:1 reads Orders -; S.M:1 reads other S"},
		{"let clause variable", `class S { Ctx db; object M(Other[] xs) => from x in xs let db = x select db.Orders; }`,
			"S.M:1 reads Orders -"},
		{"implicit lambda with two parameters", `class S { Ctx db; object M() { return (Func<Other, int, object>)((db, x) => db.Orders); } }`,
			"S.M:1 reads Orders -"},
	})
}

func TestCSharpExtractor_MemberReceiver_AmbiguousPatterns(t *testing.T) {
	const outside = "S.M:1 reads Orders -; S.M:1 reads db S; S.M:2 reads Count -; S.M:2 reads Orders Ctx; S.M:2 reads db S; S.M:2 reads other S"
	runMemberReceiverCases(t, []memberReceiverCase{
		{"nested qualified type", `class S { Ctx Models; bool M(P p) => p is P(Models.Inner.Orders(1)) && Models.Ready; bool N() => Models.Ready; }`,
			"S.M:1 reads Models S; S.M:1 reads Ready -; S.N:1 reads Models S; S.N:1 reads Ready Ctx"},
		{"typed positional pattern", `class S { Ctx db; Ctx other; int M(P p) => p is P(var(db,n), var x) ? db.Orders :
    this.db.Orders + other.Count; }`, outside},
		{"typed positional switch arm", `class S { Ctx db; Ctx other; int M(P p) => p switch { P(var(db,n), var x) => db.Orders +
    this.db.Orders + other.Count, _ => 0 }; }`, outside},
		{"tuple before conjunction", `class S { Ctx db; bool M(((Other,int),int) p) => p is (var(db,n), var x) && db.Orders == this.db.Orders; int N() => db.Orders; }`,
			"S.M:1 reads Orders -; S.M:1 reads Orders -; S.M:1 reads db S; S.M:1 reads db S; S.N:1 reads Orders Ctx; S.N:1 reads db S"},
		{"nested positional pattern", `class S { Ctx db; Ctx other; int M(((Other,int),int) p) => p is (var(db,n), var x) ? db.Orders :
    this.db.Orders + other.Count; }`, outside},
		{"parenthesized tuple argument", `class S { Ctx db; Ctx other; int M(((Other,int),int) p) => p is ((var(db,n)), var x) ? db.Orders :
    this.db.Orders + other.Count; }`, outside},
		{"nested positional pattern in switch arm", `class S { Ctx db; Ctx other; int M(((Other,int),int) p) => p switch { (var(db,n), var x) => db.Orders +
    this.db.Orders + other.Count }; }`, outside},
		{"nested positional pattern in case label", `class S { Ctx db; Ctx other; int M(((Other,int),int) p) { switch(p) { case (var(db,n), var x): return db.Orders +
    this.db.Orders + other.Count; } } }`, outside},
	})
}

func TestCSharpExtractor_MemberReceiver_AmbiguousExpressions(t *testing.T) {
	// Separate lines distinguish the bare read from the explicit receiver.
	const controls = "; S.M:2 reads Orders Ctx; S.M:2 reads db S; S.N:2 reads Orders Ctx; S.N:2 reads db S"
	const count = "S.M:1 reads Count -" + controls
	const orders = "S.M:1 reads Orders -; S.M:1 reads db S" + controls
	runMemberReceiverCases(t, []memberReceiverCase{
		{"pointer foreach", `class S { Ctx db; unsafe int M(Other*[] xs) { foreach (Other* db in xs) return db->Orders; return
    this.db.Orders; } int N() => db.Orders; }`,
			"S.M:1 reads Orders -" + controls},
		{"qualified pointer foreach", `class S { Ctx Models; Ctx db; unsafe int M(Models.Orders*[] xs) { foreach (Models.Orders* item in xs) return db.Count; return
    this.db.Orders; } int N() => db.Orders; }`,
			"S.M:1 reads Count -; S.M:1 reads Models S; S.M:1 reads Orders -; S.M:1 reads db S" + controls},
		{"await generic foreach", `class S { Ctx db; async Task<int> M(IAsyncEnumerable<List<Other>> xs) { await foreach (List<Other> db in xs) return db.Count; return
    this.db.Orders; } int N() => db.Orders; }`, count},
		{"ref generic foreach", `class S { Ctx db; int M(Span<List<Other>> xs) { foreach (ref List<Other> db in xs) return db.Count; return
    this.db.Orders; } int N() => db.Orders; }`, count},
		{"generic arguments split across property subpatterns", `class S { Ctx db; int M(Box p) => p is { X: A<Other,Other>(var(db,n), var j) } ? db.Orders :
    this.db.Orders; int N() => db.Orders; }`, orders},
		{"generic arguments split across list elements", `class S { Ctx db; int M(object[] p) => p is [A<Other,Other>(var(db,n), var j)] ? db.Orders :
    this.db.Orders; int N() => db.Orders; }`, orders},
		{"nested generic crossing the is pattern boundary", `class S { Ctx db; int M(object p) => p is A<A<A<A<A<D>>>> >(var(db,n), var j) ? db.Orders :
    this.db.Orders; int N() => db.Orders; }`, orders},
		{"generic array comparison outside the is expression", `class S { Ctx Models; Ctx db; bool M(object x) => x is P<Models.Orders>[] ? db.Ready :
    this.db.Ready; }`,
			"S.M:1 reads Models S; S.M:1 reads Orders -; S.M:1 reads Ready -; S.M:1 reads db S; S.M:2 reads Ready Ctx; S.M:2 reads db S"},
		{"qualified generic local", `class S { Ctx db; int M(object p) => p is System.Collections.Generic.List<Row> db ? db.Count :
    this.db.Orders; int N() => db.Orders; }`,
			"S.M:1 reads Count -; S.M:1 reads List -; S.M:1 reads db S" + controls},
		{"qualified generic type argument", `class S { Ctx Models; Ctx db; int M(object p) => p is A.B<Models.Orders> item ? 1 :
    this.db.Orders; int N() => db.Orders; }`,
			"S.M:1 reads B -; S.M:1 reads Models S; S.M:1 reads Orders -" + controls},
		{"three segment generic local", `class S { Ctx db; int M(object p) => p is A.C.D<Row> db ? db.Count :
    this.db.Orders; int N() => db.Orders; }`,
			"S.M:1 reads Count -; S.M:1 reads D -; S.M:1 reads db S" + controls},
		// In an if condition both comparisons sit inside the constant pattern.
		{"qualified generic in if condition", `class S { Ctx db; int M(object p) { if (p is System.Collections.Generic.List<Row> rows) return db.Count; return 0; } }`,
			"S.M:1 reads Count -; S.M:1 reads List -; S.M:1 reads db S"},
		{"qualified declaration in if condition", `class S { Ctx db; int M(object p) { if (p is System.Collections.Generic.Dictionary<Row,Row> rows) return db.Count; return 0; } }`,
			"S.M:1 reads Count Ctx; S.M:1 reads db S"},
		{"comparison after type test call", `class S { Ctx db; bool M(object p) => (p is X).ToString() == "True" && db.Ready; }`,
			"S.M:1 reads Ready Ctx; S.M:1 reads db S"},
		{"type test before conjunction", `class S { Ctx db; bool M(object p) => p is X && db.Ready; }`,
			"S.M:1 reads Ready Ctx; S.M:1 reads db S"},
		{"qualified positional pattern as call", `class S { Ctx db; int M(object p) => p is not null && p is A.C.D(var(db,n), var j) ? db.Orders :
    this.db.Orders; int N() => db.Orders; }`, orders},
		{"call on parenthesized type test", `class S { Ctx db; bool M(object p) => (p is X).Equals(db.Ready); }`,
			"S.M:1 reads Ready Ctx; S.M:1 reads db S"},
		{"explicit access inside arithmetic pattern", `class S { Ctx db; bool M(int x) => x is 1 + 2 && this.db.Ready; bool N() => db.Ready; }`,
			"S.M:1 reads Ready -; S.M:1 reads db S; S.N:1 reads Ready Ctx; S.N:1 reads db S"},
		{"arithmetic in relational pattern", `class S { Ctx db; bool M(int x) => x is > 1 + 2 && db.Ready; bool N() => db.Ready; }`,
			"S.M:1 reads Ready -; S.M:1 reads db S; S.N:1 reads Ready Ctx; S.N:1 reads db S"},
		{"inequality after null pattern", `class S { Ctx db; bool M(object x) => x is null != db.Ready; }`,
			"S.M:1 reads Ready Ctx; S.M:1 reads db S"},
		{"coalescing after null pattern", `class S { Ctx db; dynamic M(object x, dynamic f) => x is null == f ?? db.Ready; }`,
			"S.M:1 reads Ready Ctx; S.M:1 reads db S"},
		{"negated arithmetic constant", `class S { Ctx db; bool M(int x) => x is -(1 + 2) && db.Ready; }`,
			"S.M:1 reads Ready -; S.M:1 reads db S"},
		{"type test on right of bitwise and", `class S { Ctx db; bool M(object x, bool flag) { bool b = flag & x is int; return b && db.Ready; } }`,
			"S.M:1 reads Ready Ctx; S.M:1 reads db S"},
		{"comparison on right of conjunction", `class S { Ctx db; bool M(object x, int a, int b) => x is null && a < b && db.Ready; }`,
			"S.M:1 reads Ready Ctx; S.M:1 reads db S"},
		{"comparison on right of disjunction", `class S { Ctx db; bool M(int x) => x is 1 || db.Count > 0; }`,
			"S.M:1 reads Count Ctx; S.M:1 reads db S"},
		{"relational pattern on right of conjunction", `class S { Ctx db; bool M(int x) => x is 1 && db.Ready && x is > 1 + 2; }`,
			"S.M:1 reads Ready -; S.M:1 reads db S"},
		{"comparison chain outside patterns", `class S { Ctx db; bool M(Flag a, Flag b, Flag c, Flag d) => a < b <= c > d && db.Ready; }`,
			"S.M:1 reads Ready Ctx; S.M:1 reads db S"},
		{"generic foreach with unrelated field", `class S { Ctx db; bool M(List<Other>[] a) { foreach (List<Other> item in a) return db.Ready; return
    this.db.Ready; } }`,
			"S.M:1 reads Ready -; S.M:1 reads db S; S.M:2 reads Ready Ctx; S.M:2 reads db S"},
		{"simple typed foreach", `class S { Ctx db; int M(Other[] xs) { foreach (Other x in xs) return db.Orders; return 0; } }`,
			"S.M:1 reads Orders Ctx; S.M:1 reads db S"},
		{"implicit tuple foreach", `class S { Ctx db; int M((int,int)[] ps) { foreach (var (a, b) in ps) return db.Orders; return 0; } }`,
			"S.M:1 reads Orders Ctx; S.M:1 reads db S"},
		{"explicit tuple foreach", `class S { Ctx db; int M((int,int)[] ps) { foreach ((int a, int b) in ps) return db.Orders; return 0; } }`,
			"S.M:1 reads Orders Ctx; S.M:1 reads db S"},
		{"member as foreach source", `class S { Ctx db; int M() { foreach (var x in db.Items) return db.Orders; return 0; } }`,
			"S.M:1 reads Items Ctx; S.M:1 reads Orders Ctx; S.M:1 reads db S"},
		{"generic foreach", `class S { Ctx db; int M(List<Other>[] a) { foreach (List<Other> db in a) return db.Count; return
    this.db.Orders; } int N() => db.Orders; }`, count},
		{"nested generic foreach", `class S { Ctx db; int M(List<List<Other>>[] a) { foreach (List<List<Other>> db in a) return db.Count; return
    this.db.Orders; } int N() => db.Orders; }`, count},
		{"qualified generic foreach", `class S { Ctx db; int M(System.Collections.Generic.List<Other>[] a) { foreach (System.Collections.Generic.List<Other> db in a) return db.Count; return
    this.db.Orders; } int N() => db.Orders; }`,
			"S.M:1 reads Count -; S.M:1 reads List -" + controls},
		{"triple closing angle in foreach", `class S { Ctx db; int M(List<List<List<Other>>>[] a) { foreach (List<List<List<Other>>> db in a) return db.Count; return
    this.db.Orders; } int N() => db.Orders; }`, count},
		{"qualified type argument in array pattern", `class S { Ctx Models; Ctx db; bool M(object x) { if (x is P<Models.Orders>[]) return db.Ready; return
    this.db.Ready; } bool N() => db.Ready; }`,
			"S.M:1 reads Models S; S.M:1 reads Orders -; S.M:1 reads Ready -; S.M:1 reads db S; S.M:2 reads Ready Ctx; S.M:2 reads db S; S.N:2 reads Ready Ctx; S.N:2 reads db S"},
		{"generic positional switch arm", `class S { Ctx db; int M(object p) => p switch { P<Other>(var(db,n), var k) => db.Orders, _ =>
    this.db.Orders }; int N() => db.Orders; }`, orders},
		{"generic declaration with guard", `class S { Ctx db; int M(object p) => p switch { (Other<Ctx> db) when db.Orders > 0 => 1, _ =>
    this.db.Orders }; int N() => db.Orders; }`, orders},
		{"double closing angle in positional pattern", `class S { Ctx db; int M(object x) { if (x is P<A<B<C<D<Other>>> >>(var(db,n), var k)) return db.Orders; return
    this.db.Orders; } int N() => db.Orders; }`, orders},
		{"is expression as function", `class S { Ctx db; int M(object a, P p) => a is not null && p is P(var(db,n), var k) ? db.Orders :
    this.db.Orders; int N() => db.Orders; }`, orders},
		{"is pattern expression as function", `class S { Ctx db; int M(P<Other> p) => p is P<Other>(var(db,n), _) ? db.Orders :
    this.db.Orders; int N() => db.Orders; }`, orders},
		{"separate comparisons", `class S { Ctx db; bool M(int a, int b, int c, int d) => a < b && c > d && db.Ready; }`,
			"S.M:1 reads Ready Ctx; S.M:1 reads db S"},
		{"greater than", `class S { Ctx db; bool M(int a, int b) => a > b && db.Ready; }`,
			"S.M:1 reads Ready Ctx; S.M:1 reads db S"},
		{"shift in comparison", `class S { Ctx db; bool M(int a, int b, int c) => a < b + 1 >> c && db.Ready; }`,
			"S.M:1 reads Ready Ctx; S.M:1 reads db S"},
		{"relational range", `class S { Ctx db; bool M(int x) => x is > 1 and < 5 && db.Ready; }`,
			"S.M:1 reads Ready Ctx; S.M:1 reads db S"},
		{"two type arguments in foreach", `class S { Ctx db; int M(Dictionary<int, Other>[] d) { foreach (Dictionary<int, Other> kv in d) return db.Orders; return 0; } }`,
			"S.M:1 reads Orders Ctx; S.M:1 reads db S"},
		{"generic local shadows field", `class S { Ctx db; Ctx local; int M() { List<Other> local = Make(); return local.Count + db.Orders; } }`,
			"S.M:1 reads Count List; S.M:1 reads Orders Ctx; S.M:1 reads db S"},
		{"parenthesized type test", `class S { Ctx db; bool M(object p) => (p is P) && db.Ready; }`,
			"S.M:1 reads Ready Ctx; S.M:1 reads db S"},
		{"type test in argument", `class S { Ctx db; int M(object p) => Use(p is P, db.Orders); }`,
			"S.M:1 reads Orders Ctx; S.M:1 reads db S"},
		{"type test in function condition", `class S { Ctx db; int M(object p) => (p is P ? F : G)(db.Orders); }`,
			"S.M:1 reads Orders Ctx; S.M:1 reads db S"},
		{"verbatim or after type test", `class S { Ctx or; int M(object o) => o is Other or is true ? @or.Orders :
    this.or.Orders; }`,
			"S.M:1 reads Orders -; S.M:2 reads Orders Ctx; S.M:2 reads or S"},
		{"predefined relational head", `class S { Ctx db; int M(int p) { if (p is > int.MinValue) return db.Orders; return
    this.db.Orders; } int N() => db.Orders; }`,
			"S.M:1 reads MinValue -; S.M:1 reads Orders Ctx; S.M:1 reads db S" + controls},
		{"var call in foreach source", `class S { Ctx db; int[] var(Ctx x) => null; int M() { foreach (var i in var(db)) return db.Orders; return
    this.db.Orders; } }`,
			"S.M:1 reads Orders Ctx; S.M:1 reads db S; S.M:2 reads Orders Ctx; S.M:2 reads db S"},
	})
}

func TestCSharpExtractor_MemberReceiver_Nullable(t *testing.T) {
	for _, typ := range []string{"Nullable<Status>", "@Nullable<Status>", "System.Nullable<Status>", "global::System.Nullable<Status>", "Lib::Nullable<Status>"} {
		runMemberReceiverCases(t, []memberReceiverCase{
			{typ, `using System; using Lib = System; class S { ` + typ + ` db; object M() => (db.Value, this.db.HasValue, db?.Orders, this.db?.Orders); Status other; object N() => other.Orders; }`,
				"S.M:1 reads HasValue -; S.M:1 reads Orders -; S.M:1 reads Orders -; S.M:1 reads Value -; S.M:1 reads db S; S.M:1 reads db S; S.M:1 reads db S; S.N:1 reads Orders Status; S.N:1 reads other S"},
		})
	}
	runMemberReceiverCases(t, []memberReceiverCase{
		{"nullable method group and conditional field", `struct Status { public new int ToString; } class S { Status? db; System.Func<string> M() => db.ToString; int? N() => this.db?.ToString; }`,
			"S.M:1 reads ToString -; S.M:1 reads db S; S.N:1 reads ToString Status; S.N:1 reads db S"},
		{"object methods and explicit conditional value", `class S { Status? db; (System.Func<object,bool>, System.Func<int>, System.Func<System.Type>) M() => (this.db.Equals, db.GetHashCode, this.db.GetType); object N() => this.db?.Value; }`,
			"S.M:1 reads Equals -; S.M:1 reads GetHashCode -; S.M:1 reads GetType -; S.M:1 reads db S; S.M:1 reads db S; S.M:1 reads db S; S.N:1 reads Value Status; S.N:1 reads db S"},
		{"nullable member matching type name", `struct Status { public int Value; } class S { Status? Status; object M() => Status.Value; object N() => Status?.Value; }`,
			"S.M:1 reads Status S; S.M:1 reads Value -; S.N:1 reads Status S; S.N:1 reads Value Status"},
		{"nullable primary parameter", `class S(Status? db) { object M() => db.Value; object N() => db?.Value; }`,
			"S.M:1 reads Value -; S.N:1 reads Value Status"},
		{"user defined nullable generic", `class Nullable<T> { public int Orders; } class S { Nullable<Status> db; int M() => db.Orders; }`,
			"S.M:1 reads Orders -; S.M:1 reads db S"},
		{"nongeneric nullable name", `class S { Nullable db; object M() => db.Value; object N() => this.db?.Value; }`,
			"S.M:1 reads Value Nullable; S.M:1 reads db S; S.N:1 reads Value Nullable; S.N:1 reads db S"},
		{"plain and conditional value", `struct Status { public int Value { get; } public bool HasValue => true; } class S { Status? db; Status M() => db.Value; int? N() => db?.Value; }`,
			"S.M:1 reads Value -; S.M:1 reads db S; S.N:1 reads Value Status; S.N:1 reads db S"},
		{"explicit receiver", `class S { Status? db; object M() => this.db.HasValue; }`,
			"S.M:1 reads HasValue -; S.M:1 reads db S"},
		{"escaped value", `class S { Status? db; Status M() => db.\u0056alue; }`,
			`S.M:1 reads \u0056alue -; S.M:1 reads db S`},
		{"verbatim value", `class S { Status? db; object M() => db.@Value; }`,
			"S.M:1 reads @Value -; S.M:1 reads db S"},
		{"call", `class S { Status? db; object M() => db.GetValueOrDefault(); }`,
			"S.M:1 reads db S"},
		{"member", `class S { Status? db; object M() => db.GetValueOrDefault; }`,
			"S.M:1 reads GetValueOrDefault -; S.M:1 reads db S"},
		{"other member", `class S { Status? db; object M() => db.Other; }`,
			"S.M:1 reads Other Status; S.M:1 reads db S"},
		{"nonnullable value", `class S { Status db; object M() => db.Value; }`,
			"S.M:1 reads Value Status; S.M:1 reads db S"},
	})
}

// TestCSharpExtractor_MemberReceiver_PatternOperands distinguishes paths on
// the matched object and qualified constants or types from instance reads.
func TestCSharpExtractor_MemberReceiver_PatternOperands(t *testing.T) {
	runMemberReceiverCases(t, []memberReceiverCase{
		{"int maximum", `class S { Ctx db; bool M(int x) => x is int.MaxValue && db.Ready; }`,
			"S.M:1 reads MaxValue -; S.M:1 reads Ready Ctx; S.M:1 reads db S"},
		{"double NaN", `class S { Ctx db; bool M(double d) => d is double.NaN && db.Ready; }`,
			"S.M:1 reads NaN -; S.M:1 reads Ready Ctx; S.M:1 reads db S"},
		{"int minimum before or", `class S { Ctx db; bool M(int x) => x is int.MinValue or 0 && db.Ready; }`,
			"S.M:1 reads MinValue -; S.M:1 reads Ready Ctx; S.M:1 reads db S"},
		{"member chain rooted in conditional access", `class S { Ctx db; bool M(object x) => x is null || db.Items?.Child.Ready == true && db.Ready; }`,
			"S.M:1 reads Child -; S.M:1 reads Items -; S.M:1 reads Ready -; S.M:1 reads Ready -; S.M:1 reads db S"},
		{"-1", `class S { Ctx db; bool M(int x) => x is -1 && db.Ready; }`,
			"S.M:1 reads Ready Ctx; S.M:1 reads db S"},
		{"default(int)", `class S { Ctx db; bool M(int x) => x is default(int) && db.Ready; }`,
			"S.M:1 reads Ready Ctx; S.M:1 reads db S"},
		{"global::Kind.A", `class S { Ctx db; bool M(int x) => x is global::Kind.A && db.Ready; }`,
			"S.M:1 reads A -; S.M:1 reads Ready Ctx; S.M:1 reads db S"},
		{"K<Ctx>.A", `class S { Ctx db; bool M(int x) => x is K<Ctx>.A && db.Ready; }`,
			"S.M:1 reads A -; S.M:1 reads Ready Ctx; S.M:1 reads db S"},
		{"extended property", `class S { Ctx db; bool M(Box b) => b is { db.Orders: 1 } && db.Ready; }`,
			"S.M:1 reads Orders -; S.M:1 reads Ready Ctx; S.M:1 reads db S"},
		{"extended property in switch arm", `class S { Ctx db; bool M(Box b) => b switch { { db.Orders: 1 } => db.Ready, _ => false }; }`,
			"S.M:1 reads Orders -; S.M:1 reads Ready Ctx; S.M:1 reads db S"},
		{"extended property in case label", `class S { Ctx db; bool M(Box b) { switch (b) { case { db.Orders: 1 }: return db.Ready; } return false; } }`,
			"S.M:1 reads Orders -; S.M:1 reads Ready Ctx; S.M:1 reads db S"},
		{"extended property chain", `class S { Ctx db; bool M(Box b) => b is { db.Child.Orders: 1 } && db.Ready; }`,
			"S.M:1 reads Orders -; S.M:1 reads Ready Ctx; S.M:1 reads db S"},
		{"qualified type", `class S { Ctx Models; bool M(object x) => x is Models.Orders && Models.Count > 0; }`,
			"S.M:1 reads Count Ctx; S.M:1 reads Models S; S.M:1 reads Orders -"},
		{"qualified string", `class S { Ctx System; bool M(object x) => System.Ready && x is System.String; }`,
			"S.M:1 reads Ready Ctx; S.M:1 reads String -; S.M:1 reads System S"},
		{"nested namespace", `class S { Ctx System; bool M(object x) => System.Ready && x is System.Text.StringBuilder; }`,
			"S.M:1 reads Ready Ctx; S.M:1 reads StringBuilder -; S.M:1 reads System S"},
		{"qualified switch arm", `class S { Ctx Models; bool M(object x) => x switch { Models.Orders => Models.Ready, _ => false }; }`,
			"S.M:1 reads Models S; S.M:1 reads Orders -; S.M:1 reads Ready Ctx"},
		{"qualified case label", `class S { Ctx Models; bool M(object x) { switch (x) { case Models.Orders: return Models.Ready; } return false; } }`,
			"S.M:1 reads Models S; S.M:1 reads Orders -; S.M:1 reads Ready Ctx"},
		{"negated pattern", `class S { Ctx Models; bool M(object x) => x is not Models.Orders && Models.Ready; }`,
			"S.M:1 reads Models S; S.M:1 reads Orders -; S.M:1 reads Ready Ctx"},
		{"or pattern", `class S { Ctx Models; bool M(object x) => x is Models.Orders or null && Models.Ready; }`,
			"S.M:1 reads Models S; S.M:1 reads Orders -; S.M:1 reads Ready Ctx"},
		{"constant after colon", `class S { Ctx db; bool M(Box b) => b is { X: db.Max + 1 } && db.Ready; }`,
			"S.M:1 reads Max -; S.M:1 reads Ready -; S.M:1 reads db S"},
		{"relational pattern", `class S { Ctx db; bool M(int x) => x is > db.Max || db.Ready; }`,
			"S.M:1 reads Max -; S.M:1 reads Ready Ctx; S.M:1 reads db S"},
		{"comparison after pattern", `class S { Ctx db; bool M(int x) => x is > 1 and < 10 == db.Ready && db.Enabled; }`,
			"S.M:1 reads Enabled Ctx; S.M:1 reads Ready Ctx; S.M:1 reads db S"},
		{"cast operand", `class S { Ctx Kind; bool M(int x) => x is (int)Kind.A && Kind.Ready; }`,
			"S.M:1 reads A -; S.M:1 reads Kind S; S.M:1 reads Ready Ctx"},
		{"parenthesized cast operand", `class S { Ctx Kind; bool M(int x) => Kind.Ready && x is (int)(/*note*/ Kind.A); }`,
			"S.M:1 reads A -; S.M:1 reads Kind S; S.M:1 reads Ready Ctx"},
		{"parenthesized type", `class S { Ctx Models; bool M(object x) => Models.Ready && x is (Models.Orders); }`,
			"S.M:1 reads Models S; S.M:1 reads Orders -; S.M:1 reads Ready Ctx"},
		{"qualified head before conditional access", `class S { Ctx Models; bool M(object x) => x is Models.Orders && Models.Child?.Y == true; }`,
			"S.M:1 reads Child Ctx; S.M:1 reads Models S; S.M:1 reads Orders -; S.M:1 reads Y -"},
		{"qualified relational head before conditional", `class S { Ctx Kind; bool M(int x) => x is > Kind.A ? Kind.Ready : false; }`,
			"S.M:1 reads A -; S.M:1 reads Kind S; S.M:1 reads Ready Ctx"},
	})
}

func TestCSharpExtractor_MemberReceiver_PatternReads(t *testing.T) {
	const service = `class Db { public static int Orders; } class S { Ctx Db; `
	const orders = "S.M:1 reads Db S; S.M:1 reads Orders Ctx"
	runMemberReceiverCases(t, []memberReceiverCase{
		{"conditional access after pattern", service + `bool M(int x) => x is 1 && Db.Orders?.Y == true; }`,
			"S.M:1 reads Db S; S.M:1 reads Orders Ctx; S.M:1 reads Y -"},
		{"nameof in is pattern", service + `bool M(string x) => x is nameof(Db.Orders); }`, orders},
		{"nameof in switch arm", service + `bool M(string x) => x switch { nameof(Db.Orders) => true, _ => false }; }`, orders},
		{"nameof in case label", service + `bool M(string x) { switch(x) { case nameof(Db.Orders): return true; } return false; } }`, orders},
		{"nameof after colon", service + `bool M(Box x) => x is { P: nameof(Db.Orders) }; }`, orders},
		{"parenthesized nameof", service + `bool M(string x) => x is (nameof(Db.Orders)); }`, orders},
		{"comparison after constant", service + `bool M(int x) => x is 1 < Db.Orders; }`,
			"S.M:1 reads Db S; S.M:1 reads Orders Db"},
	})

	const fields = `class Db { public static bool Ready; public static int Max; } class S { Ctx Db; `
	for _, recv := range []string{"Db", "this.Db"} {
		runMemberReceiverCases(t, []memberReceiverCase{
			{"relational with " + recv, fields + `bool M(int x) => x is < 5 ? ` + recv + `.Ready : false; }`,
				"S.M:1 reads Db S; S.M:1 reads Ready Ctx"},
			{"and with " + recv, fields + `bool M(int x) => x is > 1 and < 5 ? ` + recv + `.Ready : false; }`,
				"S.M:1 reads Db S; S.M:1 reads Ready Ctx"},
			{"negated with " + recv, fields + `bool M(int x) => x is not < 5 ? ` + recv + `.Ready : false; }`,
				"S.M:1 reads Db S; S.M:1 reads Ready Ctx"},
			{"or with " + recv, fields + `bool M(int x) => x is < 5 or > 9 ? ` + recv + `.Ready : false; }`,
				"S.M:1 reads Db S; S.M:1 reads Ready Ctx"},
			{"qualified constant with " + recv, `class K { public const int A = 5; } ` + fields + `bool M(int x) => x is > K.A ? ` + recv + `.Ready : false; }`,
				"S.M:1 reads A K; S.M:1 reads Db S; S.M:1 reads Ready Ctx"},
			{"comparison with " + recv, fields + `bool M(int x) => x is < 5 == ` + recv + `.Ready ? true : false; }`,
				"S.M:1 reads Db S; S.M:1 reads Ready Ctx"},
			{"length with " + recv, fields + `int M(string x) => x.Length is < 5 ? ` + recv + `.Max : 0; }`,
				"S.M:1 reads Db S; S.M:1 reads Length -; S.M:1 reads Max Ctx"},
		})
	}
}

// TestCSharpExtractor_MemberReceiver_VarDesignation checks the designation
// directly because the identifier walk also sees these names.
func TestCSharpExtractor_MemberReceiver_VarDesignation(t *testing.T) {
	for _, tc := range []struct{ kind, expr string }{
		{"declaration_pattern", "p switch { var ((db, n), x) => db.Orders }"},
		{"var_pattern", "p is var ((db, n), x) and {} ? db.Orders : 0"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			src := []byte("class S { int M(((Other,int),int) p) => " + tc.expr + "; }")
			tree, err := parser.ParseFile(src, NewCSharpExtractor().lang)
			require.NoError(t, err)
			defer tree.Close()
			names := map[string]bool{}
			walkNodes(tree.RootNode(), func(n *sitter.Node) {
				if n.Type() == tc.kind {
					csharpDesignate(csharpVarDesignation(n, src), src, names)
				}
			})
			assert.Equal(t, map[string]bool{"db": true, "n": true, "x": true}, names)
		})
	}
}

// A contextual keyword is a legal name, and the grammar spells such an
// identifier differently from an ordinary one. It introduces its name like
// any other.
func TestCSharpExtractor_MemberReceiver_ContextualKeywordNames(t *testing.T) {
	runMemberReceiverCases(t, []memberReceiverCase{
		{"keyword-named field", `class S { Ctx file; object M() => file.Orders; }`,
			"S.M:1 reads Orders Ctx; S.M:1 reads file S"},
		{"keyword-named parameter", `class S { Ctx file; object M(Other file) { return file.Orders; } }`,
			"S.M:1 reads Orders -"},
		{"keyword-named parameter in a write", `class S { Ctx var; void M(Other var) { var.Orders = null; } }`,
			"S.M:1 writes Orders -"},
		{"keyword-named local keeps its own type", `class S { Ctx file; object M(Other x) { Other file = x; return file.Orders; } }`,
			"S.M:1 reads Orders Other"},
		{"keyword-named foreach variable", `class S { Ctx from; void M(Other[] xs) { foreach (Other from in xs) { Use(from.Orders); } } }`,
			"S.M:1 reads Orders -"},
		{"keyword-named catch variable", `class S { Ctx select; void M() { try { } catch (Other select) { Use(select.Orders); } } }`,
			"S.M:1 reads Orders -"},
		{"keyword-named pattern variable", `class S { Ctx field; object M(object o) { if (o is Other field) { return field.Orders; } return null; } }`,
			"S.M:1 reads Orders -"},
		{"keyword-named query variable", `class S { Ctx group; object M(Other[] xs) => from group in xs select group.Orders; }`,
			"S.M:1 reads Orders -"},
		{"keyword-named typed lambda parameter", `class S { Ctx file; object M() { return (Func<Other, object>)((Other file) => file.Orders); } }`,
			"S.M:1 reads Orders -"},
		{"keyword-named method type parameter", `class S { Ctx group; object M<group>() => group.Orders; }`,
			"S.M:1 reads Orders -; S.M:1 reads group S"},
	})
}

// What does not block: plain uses of the name, a binding in another
// member, and the member's own declared name.
func TestCSharpExtractor_MemberReceiver_PlainUses(t *testing.T) {
	runMemberReceiverCases(t, []memberReceiverCase{
		{"used as argument, operand, initializer value and assignment target",
			`class S { Ctx db; object M(Ctx o) { Use(db); db = o; var keep = db; if (db is null) { return keep; } return db != null ? db.Orders : null; } }`,
			"S.M:1 reads Orders Ctx"},
		{"local of that name in another method", `class S { Ctx db; object A() { Other db = null; return db.Orders; } object M() => db.Orders; }`,
			"S.A:1 reads Orders Other; S.M:1 reads Orders Ctx; S.M:1 reads db S"},
		{"property named like its own type", `class S { Hue Hue => Hue.Orders; }`,
			"S.Hue:1 reads Hue S; S.Hue:1 reads Orders Hue"},
		{"field named like its own type, read in its initializer", `class S { static Hue Hue = Hue.Orders; }`,
			"S.Hue:1 reads Hue S; S.Hue:1 reads Orders Hue"},
		{"escaped receiver", "class S { Ctx db; object M() => " + csharpEscapedD + "b.Orders; }",
			"S.M:1 reads Orders Ctx"},
		{"escaped member name", "class S { Ctx " + csharpEscapedD + "b; object M() => db.Orders; }",
			"S.M:1 reads Orders Ctx"},
		// A top-level local is looked up only after the class's own members.
		{"top-level local beside a class", "var db = new Other();\nUse(db.Orders);\nclass S { Ctx db; object M() => db.Orders; }",
			"S.M:3 reads Orders Ctx; S.M:3 reads db S"},
		// An ordinary tuple argument is a use, nested or not.
		{"tuple arguments", `class S { Ctx db; object M(int n, int x) { Use((db, 1)); Use((x, (db, n))); return db.Orders; } }`,
			"S.M:1 reads Orders Ctx; S.M:1 reads db S"},
	})
}

// The language drops formatting characters when it compares identifiers;
// this step compares spellings. A file that holds such a character
// anywhere, written out or escaped, is left entirely to the ladder that
// existed before. A byte-order mark at the start of the file is no such
// character.
func TestCSharpExtractor_MemberReceiver_FormatCharacters(t *testing.T) {
	runMemberReceiverCases(t, []memberReceiverCase{
		{"parameter spelled with an escaped zero-width joiner", "class S { Ctx db; object M(Other d" + csharpEscapedZWJ + "b) => db.Orders; }",
			"S.M:1 reads Orders -; S.M:1 reads db S"},
		{"parameter spelled with a zero-width joiner", "class S { Ctx db; object M(Other d" + csharpLiteralZWJ + "b) => db.Orders; }",
			"S.M:1 reads Orders -; S.M:1 reads db S"},
		{"field and its receiver spelled with a zero-width joiner beside a parameter",
			"class S { Ctx d" + csharpEscapedZWJ + "b; object M(Other db) => d" + csharpEscapedZWJ + "b.Orders; }",
			"S.M:1 reads Orders -; S.M:1 reads d" + csharpEscapedZWJ + "b S"},
		{"field spelled with a zero-width joiner beside a primary parameter", "class S(Ctx db) { Other d" + csharpEscapedZWJ + "b; object M() => db.Orders; }",
			"S.M:1 reads Orders -"},
		{"primary parameter spelled with a zero-width joiner beside a field", "class S(Other d" + csharpLiteralZWJ + "b) { static Ctx db; object F = db.Orders; }",
			"S.F:1 reads Orders -; S.F:1 reads db S"},
		{"using alias spelled with a zero-width joiner", "using C" + csharpEscapedZWJ + "tx = Data.Real;\nclass S { Ctx db; object M() => db.Orders; }",
			"S.M:2 reads Orders -; S.M:2 reads db S"},
		{"formatting character in a string elsewhere in the file", "class S { Ctx db; string mark = \"" + csharpLiteralZWJ + "\"; object M() => db.Orders; }",
			"S.M:1 reads Orders -; S.M:1 reads db S"},
		{"byte-order mark at the start of the file", csharpBOM + "class S { Ctx db; object M() => db.Orders; }",
			"S.M:1 reads Orders Ctx; S.M:1 reads db S"},
	})
}

// A type parameter in scope is neither the member nor a type of that
// name, however either side spells it, and a member typed by one has no
// nameable type. Only the type parameters in scope where the member is
// declared count: a method's own do not rename a field's type. Only a
// type-name guess is taken back: a local or a parameter of that name is a
// value, and an indexer's body is left alone.
func TestCSharpExtractor_MemberReceiver_TypeParameter(t *testing.T) {
	runMemberReceiverCases(t, []memberReceiverCase{
		{"method type parameter named like a field", `class S { Ctx Db; object M<Db>() => Db.Orders; object N() => Db.Orders; }`,
			"S.M:1 reads Db S; S.M:1 reads Orders -; S.N:1 reads Db S; S.N:1 reads Orders Ctx"},
		{"verbatim method type parameter named like a field", `class S { Ctx db; object M<@db>() => db.Orders; }`,
			"S.M:1 reads Orders -; S.M:1 reads db S"},
		{"method type parameter named like a type in the file", `class Gizmo { } class S { object M<Gizmo>() => Gizmo.Orders; }`,
			"S.M:1 reads Orders -"},
		{"type parameter of the enclosing type named like a type in the file", `class Gizmo { } class S<Gizmo> { object M() => Gizmo.Orders; }`,
			"S.M:1 reads Orders -"},
		{"field typed by the enclosing type's parameter", `class S<T> { T db; object M() => db.Orders; }`,
			"S.M:1 reads Orders -; S.M:1 reads db S"},
		{"field typed by a verbatim type parameter", `class S<@T> { T db; object M() => db.Orders; }`,
			"S.M:1 reads Orders -; S.M:1 reads db S"},
		{"primary parameter typed by the enclosing type's parameter", `class S<T>(T db) { object M() => db.Orders; }`,
			"S.M:1 reads Orders -"},
		{"typed local named like a type parameter of the enclosing type", `class S<List> { int M() { List<int> List = new(); return List.Count; } }`,
			"S.M:1 reads Count List"},
		{"parameter named like a type parameter and a type of the file", `class T { } class S<T> { object M(global::T T) => T.Orders; }`,
			"S.M:1 reads Orders T"},
		{"type parameter in an indexer keeps the type-name guess it had", `class Gizmo { } class S<Gizmo> { object this[int i] => Gizmo.Orders; }`,
			"S.this[]:1 reads Orders Gizmo"},
		{"method type parameter named like the type of a field and of a primary parameter",
			`class S(Ctx first) { Ctx db; object M<Ctx>() => db.Orders; object O<Ctx>() => first.Orders; }`,
			"S.M:1 reads Orders Ctx; S.M:1 reads db S; S.O:1 reads Orders Ctx"},
	})
}

// Only a simple, generic or nullable type name is a stamp; every other
// declared shape declines.
func TestCSharpExtractor_MemberReceiver_TypeShapes(t *testing.T) {
	var cases []memberReceiverCase
	for _, c := range [][2]string{
		{"IRepo<Order>", "IRepo"}, {"IRepo<Order>?", "IRepo"}, {"Ctx?", "Ctx"}, {"NotInThisFile", "NotInThisFile"},
		{"@Ctx", "Ctx"}, {"string", "-"}, {"dynamic", "-"}, {"Ctx[]", "-"}, {"(Ctx, int)", "-"}, {"Ctx*", "-"},
		{"delegate*<Ctx, void>", "-"}, {"Billing.Ctx", "-"}, {"global::Data.Ctx", "-"}, {"Outer<Order>.Ctx", "-"},
		{"Alias", "-"}, {"TContext", "-"}, {"lowercase", "-"}, {"élem", "-"},
	} {
		cases = append(cases, memberReceiverCase{c[0], "using Alias = Data.Ctx;\nunsafe class S<TContext> { " + c[0] +
			" _f; object M() => _f.Orders; }", "S.M:2 reads Orders " + c[1] + "; S.M:2 reads _f S"})
	}
	runMemberReceiverCases(t, cases)
}

// A member is looked up before a type of the same name: its declared type
// is the stamp, and a member that gives none takes the type-name guess
// away without taking the edge. A nested type is the type its name says.
func TestCSharpExtractor_MemberReceiver_MemberBeforeType(t *testing.T) {
	runMemberReceiverCases(t, []memberReceiverCase{
		{"field beside a type of its name", `class Other { } class S { Ctx Other; object M() => Other.Orders; }`,
			"S.M:1 reads Orders Ctx; S.M:1 reads Other S"},
		{"declining field beside a type of its name, outermost and chained",
			`class Other { } class S { string Other; object M() => Other.Orders; object C() => Other.Orders.Find(1); }`,
			"S.C:1 reads Orders -; S.C:1 reads Other S; S.M:1 reads Orders -; S.M:1 reads Other S"},
		{"field named like its own type", `class Color { } class S { Color Color; object M() => Color.Orders; }`,
			"S.M:1 reads Color S; S.M:1 reads Orders Color"},
		{"type name the enclosing type does not declare", `class Other { } class S { Ctx db; object M() => Other.Orders; }`,
			"S.M:1 reads Orders Other"},
		{"nested enum and nested class", `class S {
    public enum Mode { Off, On }
    class Limits { public static Limits Default; }
    Mode current = Mode.Off;
    bool IsOff() { return current == Mode.Off; }
    int Rank(Mode m) { switch (m) { case Mode.Off: return 0; } return 1; }
    int Chained() => Limits.Default.Off;
}`,
			"S.Chained:7 reads Default Limits; S.Chained:7 reads Off -; S.IsOff:5 reads Off Mode; S.Rank:6 reads Off Mode; S.current:4 reads Off Mode"},
		// A member whose declared type declines takes the type-name guess
		// away, also where that type ends in the member's own name: one file
		// cannot tell whether the declared type is the type of that name it
		// declares (Color Color) or another one.
		{"qualified property type named like the property", `enum Status { Active } class S { Models.Status Status { get; } object M() => Status.Active; }`,
			"S.M:1 reads Active -; S.M:1 reads Status S"},
		{"alias-qualified field type named like the field", `enum Status { Active } class S { global::Models.Status Status; object M() => Status.Active; }`,
			"S.M:1 reads Active -; S.M:1 reads Status S"},
		{"this-qualified property whose qualified type is named like it", `enum Status { Active } class S { Models.Status Status { get; } object M() => this.Status.Active; }`,
			"S.M:1 reads Active -; S.M:1 reads Status S"},
		{"qualified primary parameter type named like the parameter", `enum Status { Active } class S(Models.Status Status) { object M() => Status.Active; }`,
			"S.M:1 reads Active -"},
		{"qualified type of another name", `enum Status { Active } class S { Models.Mode Status { get; } object M() => Status.Active; }`,
			"S.M:1 reads Active -; S.M:1 reads Status S"},
		{"using alias named like the field beside a type of that name",
			`class Status { public object Orders; } namespace App { using Status = Models.Mode; class S { Status Status; object M() => Status.Orders; } }`,
			"S.M:1 reads Orders -; S.M:1 reads Status S"},
		{"using alias named like the field beside a type of that name in another namespace",
			`namespace Decoy { class Status { public object Orders; } } namespace App { using Status = Models.Mode; class S { Status Status; object M() => Status.Orders; } }`,
			"S.M:1 reads Orders -; S.M:1 reads Status S"},
		{"qualified framework type beside a type of its name", `class Version { } class S { System.Version Version; object M() => Version.Major; }`,
			"S.M:1 reads Major -; S.M:1 reads Version S"},
		{"nullable alias-qualified type named like the field", `struct Status { public int Value { get; } } class S { global::Status? Status; object M() => Status.Value; }`,
			"S.M:1 reads Status S; S.M:1 reads Value -"},
		{"dynamic field beside a class named dynamic", `namespace Decoy { class @dynamic { public object Orders; } } class S { dynamic dynamic; object M() => dynamic.Orders; }`,
			"S.M:1 reads Orders -; S.M:1 reads dynamic S"},
		{"qualified type named like the property beside a type of that name in another namespace",
			`namespace Decoy { enum Status { Active } } class S { Models.Status Status { get; } object M() => Status.Active; }`,
			"S.M:1 reads Active -; S.M:1 reads Status S"},
	})
}

// Receivers the enclosing type's own file cannot explain keep what they
// had: an inherited member, an unknown name, an outer type's member, a
// wrapped name, an invocation, a static type name. In a chain only the
// first link names a member. Dotted namespace qualification stays silent
// apart from its outermost link, also in a type the step consults.
func TestCSharpExtractor_MemberReceiver_Untypable(t *testing.T) {
	runMemberReceiverCases(t, []memberReceiverCase{
		{"inherited member", `class B { protected Ctx _i; } class S : B { object M() => _i.Orders; }`,
			"S.M:1 reads Orders -"},
		{"unknown name", `class S { Ctx db; object M() => _nowhere.Orders; }`,
			"S.M:1 reads Orders -"},
		{"outer type's member from a nested type", `class O { Ctx db; class S { object M() => db.Orders; } }`,
			"S.M:1 reads Orders -"},
		{"null-forgiving receiver", `class S { Ctx db; object M() => db!.Orders; }`,
			"S.M:1 reads Orders -"},
		{"parenthesized receiver", `class S { Ctx db; object M() => (db).Orders; }`,
			"S.M:1 reads Orders -"},
		{"invocation receiver keeps its chain typing", `class Ctx { } class S { Ctx Make() => null; object M() => Make().Orders; }`,
			"S.M:1 reads Orders Ctx"},
		{"static access to a type in the file", `class Registry { } class S { Ctx db; object M() => Registry.Orders; }`,
			"S.M:1 reads Orders Registry"},
		// nint and nuint are legal member names, but the grammar reads a
		// bare one as a builtin type, which is no receiver this step takes.
		{"member named nint", `class S { Ctx nint; object M() => nint.Orders; }`,
			"S.M:1 reads Orders -"},
		{"multi-hop chain", `class S { Wrapper _w; object M() => _w.Inner.Orders; }`,
			"S.M:1 reads Inner Wrapper; S.M:1 reads Orders -; S.M:1 reads _w S"},
		{"namespace chain", `using System.Threading.Tasks;
class S { Ctx _db; Task Idle() { return System.Threading.Tasks.Task.CompletedTask; } }`,
			"S.Idle:2 reads CompletedTask -"},
	})
}

// Two declarations sharing one type ID leave no way to tell whose members
// a site sees, so neither is typed - outermost, chained (which still emits
// nothing) and this-qualified - whichever declaration holds the field.
func TestCSharpExtractor_MemberReceiver_DuplicateDeclaration(t *testing.T) {
	const reads = `Ctx db; object M() => db.Orders; object C() => db.Orders.Find(1); object T() => this.db.Orders; `
	cases := []memberReceiverCase{
		{"namespace twins", `namespace A { class S { ` + reads + `} } namespace B { class S { Other db; } }`,
			"S.C:1 reads db S; S.M:1 reads Orders -; S.M:1 reads db S; S.T:1 reads Orders -; S.T:1 reads db S"},
		{"nested twins", `class S { ` + reads + `} class Shelf { class S { Other db; } }`,
			"S.C:1 reads db S; S.M:1 reads Orders -; S.M:1 reads db S; S.T:1 reads Orders -; S.T:1 reads db S"},
		{"generic and non-generic twins", `class S { ` + reads + `} class S<T> { Other db; }`,
			"S.C:1 reads db S; S.M:1 reads Orders -; S.M:1 reads db S; S.T:1 reads Orders -; S.T:1 reads db S"},
		{"partial parts, the reading part first", `partial class S { ` + reads + `} partial class S { }`,
			"S.C:1 reads db S; S.M:1 reads Orders -; S.M:1 reads db S; S.T:1 reads Orders -; S.T:1 reads db S"},
		{"partial parts, the reading part second", `partial class S { } partial class S { ` + reads + `}`,
			"S.C:1 reads db S; S.M:1 reads Orders -; S.M:1 reads db S; S.T:1 reads Orders -; S.T:1 reads db S"},
		{"interface twins", `interface S { Ctx Db { get; } object M() => Db.Orders; } interface S<T> { }`,
			"S.M:1 reads Db S; S.M:1 reads Orders -"},
	}
	runMemberReceiverCases(t, cases)
	for _, c := range cases {
		result, err := NewCSharpExtractor().Extract("Svc.cs", []byte(c.src))
		require.NoError(t, err)
		marked := false
		for _, n := range result.Nodes {
			marked = marked || (n.ID == "Svc.cs::S" && n.Meta["duplicate_decl"] == true)
		}
		assert.True(t, marked, "%s: the fixture must produce a type marked duplicate_decl", c.name)
	}
}

// Indexers and event accessors are left alone, and so are the contextual
// names value and field inside a property's accessors - also where a field
// declared before an explicit interface property shares its node. value is
// left alone anywhere in a property; field is a plain name in a property's
// attributes and initializer.
func TestCSharpExtractor_MemberReceiver_ExcludedOwners(t *testing.T) {
	runMemberReceiverCases(t, []memberReceiverCase{
		{"indexer, event accessor, value and field", `class S {
    Ctx db; Ctx value; Ctx field;
    void Use(object o) { }
    object this[Other db] => db.Orders;
    object this[string s] => this.db.Orders;
    object P { get => db.Orders; set { Use(value.Orders); } }
    object Q { get => value.Orders; }
    Other F { get { Use(field.Orders); return null; } }
    object AtField { get => @field.Orders; }
    object InMethod() => field.Orders;
    event Handler E { add { Use(db.Orders); } remove { } }
    object T => this.db.Orders;
}`,
			"S.AtField:9 reads Orders Ctx; S.E:11 reads Orders -; S.E:11 reads db S; S.F:8 reads Orders -; S.F:8 reads field S; S.InMethod:10 reads Orders Ctx; S.InMethod:10 reads field S; S.P:6 reads Orders -; S.P:6 reads Orders Ctx; S.P:6 reads db S; S.P:6 reads value S; S.Q:7 reads Orders -; S.Q:7 reads value S; S.T:12 reads Orders Ctx; S.T:12 reads db S; S.this[]:4 reads Orders -; S.this[]:4 reads db S; S.this[]_L5:5 reads Orders -; S.this[]_L5:5 reads db S"},
		{"value in a property initializer", `class S(Ctx value) { object X { get; } = value.Orders; }`,
			"S.X:1 reads Orders -"},
		{"value in a property's attribute", `class S { Ctx value; [A(nameof(value.Orders))] int P { get; } }`,
			"S.P:1 reads Orders -; S.P:1 reads value S"},
		{"field in an expression-bodied property", `class S { Ctx field; object P => field.Orders; }`,
			"S.P:1 reads Orders -; S.P:1 reads field S"},
		{"field in a property's attribute", `class S { static Ctx field; [Obsolete(nameof(field.Orders))] Ctx P { get; set; } }`,
			"S.P:1 reads Orders Ctx; S.P:1 reads field S"},
		{"value in an explicit interface setter after a field of the property's name",
			`class S : I { Ctx value; int P; Other I.P { set { Use(value.Orders); } } }`,
			"S.P:1 reads Orders -"},
		{"field in an explicit interface getter after a field of the property's name",
			`class S : I { Ctx field; int P; Other I.P { get { Use(field.Orders); return null; } } }`,
			"S.P:1 reads Orders -; S.P:1 reads field S"},
		{"value in an indexer's setter", `class S { Ctx value; object this[int i] { get => null; set { Use(value.Orders); } } }`,
			"S.this[]:1 reads Orders -; S.this[]:1 reads value S"},
		{"value in an event's accessors", `class S { Ctx value; event Handler E { add { Use(value.Orders); } remove { Use(value.Orders); } } }`,
			"S.E:1 reads Orders -; S.E:1 reads Orders -; S.E:1 reads value S"},
		// @value names the setter's parameter as value does.
		{"verbatim value in a setter", `class S { Ctx value; object P { get => null; set { Use(@value.Orders); } } }`,
			"S.P:1 reads Orders -"},
	})
}

// TestCSharpExtractor_MemberReceiver_ExtensionBlock checks that the
// extension block's members see the static class's own members, and its
// receiver parameter hides one of the same name; value and field are an
// accessor's own there as anywhere. No access edge comes out of an
// extension member, so the member step's own answer is pinned, per access
// in source order: the type it decides, or ? where it leaves the site to
// the ladder.
func TestCSharpExtractor_MemberReceiver_ExtensionBlock(t *testing.T) {
	for _, c := range []memberReceiverCase{
		{"static field", `static class E { static Ctx db; extension(Other o) { object P => db.Orders; object M() => db.Orders; } }`,
			"Ctx Ctx"},
		{"receiver parameter", `static class E { static Ctx db; extension(Other db) { object P => db.Orders; } }`,
			"?"},
		{"value in a property's setter", `static class E { static Ctx value; extension(Other o) { object P { get => null; set { Use(value.Orders); } } } }`,
			"?"},
		{"field in a property's getter", `static class E { static Ctx field; extension(Other o) { object P { get => field.Orders; } } }`,
			"?"},
		{"value in a setter and in a method", `static class E { static Ctx value; extension(Other o) { object P { set { Use(value.Orders); } } object M() => value.Orders; } }`,
			"? Ctx"},
		{"field in a getter and in a method", `static class E { static Ctx field; extension(Other o) { object P { get => field.Orders; } object M() => field.Orders; } }`,
			"? Ctx"},
	} {
		t.Run(c.name, func(t *testing.T) {
			src := []byte(c.src)
			tree, err := parser.ParseFile(src, NewCSharpExtractor().lang)
			require.NoError(t, err)
			defer tree.Close()
			require.True(t, csharpMemberReceiversAllowed(tree.RootNode(), src))
			r := &csharpMemberReceivers{src: src, filePath: "Svc.cs", result: &parser.ExtractionResult{}}
			var got []string
			walkNodes(tree.RootNode(), func(n *sitter.Node) {
				if n.Type() != "member_access_expression" {
					return
				}
				if typ, decided := r.receiverType(csharpDeferredAccess{node: n}); decided {
					got = append(got, typ)
				} else {
					got = append(got, "?")
				}
			})
			assert.Equal(t, c.want, strings.Join(got, " "), "source:\n%s", c.src)
		})
	}
}

// Verbatim spellings and their plain forms name the same member, the
// same type and the same enclosing type.
func TestCSharpExtractor_MemberReceiver_VerbatimName(t *testing.T) {
	runMemberReceiverCases(t, []memberReceiverCase{
		{"receiver, member, keyword and type names", `class S {
    Ctx db; Ctx @event; Ctx @at;
    object Receiver() => @db.Orders;
    object Keyword() => @event.Orders;
    object Member() => at.Orders;
}
class @class { Ctx db; object M() => db.Orders; }`,
			"S.Keyword:4 reads @event S; S.Keyword:4 reads Orders Ctx; S.Member:5 reads Orders Ctx; S.Receiver:3 reads Orders Ctx; class.M:7 reads Orders Ctx; class.M:7 reads db class"},
	})
}

// Conditional compilation hides from the parser which declarations are
// live: a member under a false branch still parses, a nested type under a
// true one may not. A file with such a directive is left entirely to the
// ladder that existed before.
func TestCSharpExtractor_MemberReceiver_ConditionalCompilation(t *testing.T) {
	runMemberReceiverCases(t, []memberReceiverCase{
		{"field under a false branch beside a primary parameter", "class S(Ctx db) {\n#if false\n    Other db = null;\n#endif\n    object M() => db.Orders;\n}",
			"S.M:5 reads Orders -; S.M:5 reads db S"},
		{"nested type under a true branch beside a primary parameter", "class S(Ctx db) {\n#if true\n    class db { }\n#endif\n    object M() => db.Orders;\n}",
			"S.M:5 reads Orders db"},
		{"plain field in a file with a directive", "class S {\n    Ctx db;\n#if DEBUG\n    int extra;\n#endif\n    object M() => db.Orders;\n}",
			"S.M:6 reads Orders -; S.M:6 reads db S"},
		{"type parameter keeps the type-name guess it had", "class Gizmo { }\nclass S {\n#if DEBUG\n    int extra;\n#endif\n    object M<Gizmo>() => Gizmo.Orders;\n}",
			"S.M:6 reads Orders Gizmo"},
		{"spaced directive around a nested type", "class S(Ctx db) {\n# if true\n    class db { }\n# endif\n    object M() => db.Orders;\n}",
			"S.M:5 reads Orders db"},
		{"indented and spaced directive around a field", "class S(Ctx db) {\n  #  if false\n    Other db = null;\n  #  endif\n    object M() => db.Orders;\n}",
			"S.M:5 reads Orders -"},
		{"directive on the first line after a byte-order mark", csharpBOM + "#if false\n#endif\nclass S { Ctx db; object M() => db.Orders; }",
			"S.M:3 reads Orders -; S.M:3 reads db S"},
		{"61 blanks between the hash and if", "class S(Ctx db) {\n#" + strings.Repeat(" ", 61) + "if false\n    Other db = null;\n#endif\n    object M() => db.Orders;\n}",
			"S.M:5 reads Orders -"},
		{"62 blanks between the hash and if", "class S(Ctx db) {\n#" + strings.Repeat(" ", 62) + "if false\n    Other db = null;\n#endif\n    object M() => db.Orders;\n}",
			"S.M:5 reads Orders -"},
		{"65 blanks and tabs between the hash and if", "class S(Ctx db) {\n#" + strings.Repeat(" \t", 32) + " if false\n    Other db = null;\n#endif\n    object M() => db.Orders;\n}",
			"S.M:5 reads Orders -"},
		// Text that only looks like a directive costs nothing.
		{"directive text in a string and in comments", "class S {\n    const string Msg = \"#ifdef\"; // #if DEBUG\n    /*\n#if X\n    */\n    Ctx db;\n    object M() => db.Orders;\n}",
			"S.M:7 reads Orders Ctx; S.M:7 reads db S"},
	})
}

func TestCSharpExtractor_MemberReceiver_ConditionalLine(t *testing.T) {
	for _, line := range []string{"#iffy", "#elsewhere", "#elifdef"} {
		t.Run(line, func(t *testing.T) {
			_, conditional := csharpScanText([]byte(line))
			assert.False(t, conditional)
		})
	}
}

// TestCSharpExtractor_MemberReceiver_UnmarkDirectives checks line matching and copy-on-write.
func TestCSharpExtractor_MemberReceiver_UnmarkDirectives(t *testing.T) {
	for _, tc := range []struct {
		name, src, want string
		marked          bool
	}{
		{"LF", "\f    \nX", "     \nX", true},
		{"blanked CRLF", "X\r\n\f     \nY", "X\r\n      \nY", true},
		{"tabs", "\t \f \t\n", "\t   \t\n", true},
		{"EOF", "X\n  \f", "X\n   ", true},
		{"consecutive", "\f\n\f\n", " \n \n", true},
		{"mid-line", "A\fB", "A\fB", false},
		{"string", "\"\f\"", "\"\f\"", false},
		{"directive", "#\fif X\n", "#\fif X\n", false},
		{"two on one line", "\f \t\f\n", "\f \t\f\n", false},
		{"CR", "\f \r\n", "\f \r\n", false},
		{"mixed", "\f\n#\fif X\n\f", " \n#\fif X\n ", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := []byte(tc.src)
			out, marked := csharpUnmarkDirectives(src)
			assert.Equal(t, tc.marked, marked)
			assert.Equal(t, tc.want, string(out))
			assert.Equal(t, tc.src, string(src))
			if !marked {
				assert.Same(t, &src[0], &out[0])
			}
		})
	}
	t.Run("fast path", func(t *testing.T) {
		src := []byte("class C {}")
		var out []byte
		var marked bool
		allocs := testing.AllocsPerRun(100, func() {
			out, marked = csharpUnmarkDirectives(src)
		})
		assert.False(t, marked)
		assert.Same(t, &src[0], &out[0])
		assert.Zero(t, allocs)
	})
}

// TestCSharpExtractor_MemberReceiver_FormFeed checks field text and receiver evidence in C# and Razor.
func TestCSharpExtractor_MemberReceiver_FormFeed(t *testing.T) {
	for _, tc := range []struct {
		name, gap, wantGap string
		typed              bool
	}{
		{"marked", "\n\t\f  \n", "\n\t   \n", false},
		{"mixed", "\n\f    \n\f     \n\t\f\f \n", "\n     \n      \n\t\f\f \n", false},
		{"spaces", "\n\t   \n", "\n\t   \n", true},
		{"literal", "\f", "\f", false},
	} {
		members := "Ctx db;\nList<" + tc.gap + "Item> items;\nobject Read() => db.Orders;\n"
		for _, host := range []struct {
			file      string
			extractor parser.Extractor
			source    string
		}{
			{"S.cs", NewCSharpExtractor(), "class S {\n" + members + "}"},
			{"Wrapper.cs", NewCSharpExtractor(), "class __RazorCode {\n" + members + "}"},
			{"S.razor", NewRazorExtractor(), "@code {\n" + members + "}\n"},
			{"S.cshtml", NewRazorExtractor(), "@functions {\n" + members + "}\n"},
		} {
			t.Run(tc.name+"/"+host.file, func(t *testing.T) {
				src := []byte(host.source)
				result, err := host.extractor.Extract(host.file, src)
				require.NoError(t, err)
				assert.Equal(t, host.source, string(src))
				items := nodeByName(nodesOfKind(result.Nodes, graph.KindField), "items")
				require.NotNil(t, items)
				isCS := strings.HasSuffix(host.file, ".cs")
				gap := tc.wantGap
				if !isCS {
					gap = tc.gap
				}
				assert.Equal(t, "List<"+gap+"Item>", items.Meta["field_type"])
				reads := fieldEdgesTo(edgesOfKind(result.Edges, graph.EdgeReads), "Orders")
				require.Len(t, reads, 1)
				if tc.typed && isCS {
					assert.Equal(t, "Ctx", reads[0].Meta["receiver_type"])
				} else {
					assert.NotContains(t, reads[0].Meta, "receiver_type")
				}
			})
		}
	}
}

// Where the grammar gives up on a stretch of source it can drop the very
// declaration that hides a member - a local named by a contextual keyword
// it does not accept as a name. A file whose tree has an error or a
// missing node is left entirely to the ladder that existed before.
func TestCSharpExtractor_MemberReceiver_ParseErrors(t *testing.T) {
	runMemberReceiverCases(t, []memberReceiverCase{
		{"local named with", `class S { Ctx with; object M(Other x) { Other with = x; return with.Orders; } }`,
			"S.M:1 reads Orders -; S.M:1 reads with S"},
		{"lambda parameter named async", `class S { Ctx async; object M(Other x) { Func<Other, object> f = async => @async.Orders; return f(x); } }`,
			"S.M:1 reads Orders -"},
		{"pattern variable named and", `class S { Ctx and; object M(object o) => o is Other and ? and.Orders : null; }`,
			"S.M:1 reads Orders -; S.M:1 reads and S"},
		{"syntax error elsewhere in the file", `class S { Ctx db; object M() => db.Orders; } class Broken { int = ; }`,
			"S.M:1 reads Orders -; S.M:1 reads db S"},
	})
}

// The language ends a line, and with it a comment, at characters the
// grammar reads as ordinary text, and it skips white space the grammar
// does not. A file that holds any white space or line break other than
// space, tab, LF and CRLF is left entirely to the ladder that existed
// before.
func TestCSharpExtractor_MemberReceiver_UnusualWhitespace(t *testing.T) {
	runMemberReceiverCases(t, []memberReceiverCase{
		{"line separator ending a comment before a local", "class S { Ctx db; object M() { // note" + csharpLineSeparator + "Other db = null;\n    return db.Orders; } }",
			"S.M:2 reads Orders -; S.M:2 reads db S"},
		{"next-line character ending a comment before a local", "class S { Ctx db; object M() { // note" + csharpNextLine + "Other db = null;\n    return db.Orders; } }",
			"S.M:2 reads Orders -; S.M:2 reads db S"},
		{"form feed after the hash of a directive", "class S(Ctx db) {\n#\fif false\n    Other db;\n#endif\n    object M() => db.Orders;\n}",
			"S.M:5 reads Orders -; S.M:5 reads db S"},
		{"line of a form feed and spaces", "class S {\n    Ctx db;\n\f   \n    object M() => db.Orders;\n}",
			"S.M:4 reads Orders -; S.M:4 reads db S"},
		{"no-break space before a directive", "class S {\n    Ctx db;\n" + csharpNoBreakSpace + "#if false\n#endif\n    object M() => db.Orders;\n}",
			"S.M:5 reads Orders -; S.M:5 reads db S"},
		{"lone carriage returns as line breaks", "class S {\r    Ctx db;\r    object M() => db.Orders;\r}",
			"S.M:1 reads Orders -; S.M:1 reads db S"},
		{"vertical tab", "class S { Ctx db;\v object M() => db.Orders; }",
			"S.M:1 reads Orders -; S.M:1 reads db S"},
		{"no-break space in a string elsewhere in the file", "class S { Ctx db; string s = \"a" + csharpNoBreakSpace + "b\"; object M() => db.Orders; }",
			"S.M:1 reads Orders -; S.M:1 reads db S"},
		{"tabs and CRLF line breaks", "class S {\r\n\tCtx db;\r\n\tobject M() => db.Orders;\r\n}",
			"S.M:3 reads Orders Ctx; S.M:3 reads db S"},
	})
}

// An empty file and members without member-access syntax extract cleanly
// and emit no access edge.
func TestCSharpExtractor_MemberReceiver_EmptyInput(t *testing.T) {
	runMemberReceiverCases(t, []memberReceiverCase{
		{"empty source", "",
			""},
		{"no access syntax", `class S(Ctx db) { readonly Ctx _db = null; int One(int a) { return a + 1; } }`,
			""},
	})
}

// The C# extractor runs over a Razor @code block, but the host can rename
// types and add members the block does not show (a type parameter, a using
// alias, another block). A Razor host is left exactly as it was: the field
// receiver gets no type.
func TestRazorExtractor_MemberReceiver_CodeBlock(t *testing.T) {
	runMemberReceiverCasesIn(t, "Orders.razor", NewRazorExtractor(), []memberReceiverCase{
		{"field receiver in a code block", "@page \"/orders\"\n\n@code {\n    private Ctx _db;\n    private object Find() => _db.Orders;\n}\n",
			"__RazorCode.Find:5 reads Orders -; __RazorCode.Find:5 reads _db __RazorCode"},
	})
}

// Extraction must stay linear in the number of receiver sites: the member
// index is built once per type declaration and each member is read once,
// so doubling n should roughly double the time in both shapes - a class of
// n fields each read by one method, and a 200-parameter primary
// constructor whose n methods read names nothing declares (the miss path).
func BenchmarkCSharpExtractMemberReceiverHeavy(b *testing.B) {
	fields := func(n int) []byte {
		var sb strings.Builder
		sb.WriteString("namespace App {\npublic class Heavy {\n")
		for i := range n {
			fmt.Fprintf(&sb, "    private Dep%d _f%d;\n", i, i)
		}
		for i := range n {
			fmt.Fprintf(&sb, "    public object M%d() => _f%d.Value;\n", i, i)
		}
		sb.WriteString("}\n}\n")
		return []byte(sb.String())
	}
	primaryMiss := func(n int) []byte {
		var sb strings.Builder
		sb.WriteString("namespace App {\npublic class Heavy(")
		for i := range 200 {
			if i > 0 {
				sb.WriteString(", ")
			}
			fmt.Fprintf(&sb, "Dep%d p%d", i, i)
		}
		sb.WriteString(") {\n")
		for i := range n {
			fmt.Fprintf(&sb, "    public object M%d() => _u%d.Value;\n", i, i)
		}
		sb.WriteString("}\n}\n")
		return []byte(sb.String())
	}
	for _, shape := range []struct {
		name  string
		build func(int) []byte
	}{{"fields", fields}, {"primary_miss", primaryMiss}} {
		for _, n := range []int{1000, 2000} {
			src := shape.build(n)
			b.Run(fmt.Sprintf("%s/n=%d", shape.name, n), func(b *testing.B) {
				e := NewCSharpExtractor()
				b.ReportAllocs()
				for b.Loop() {
					if _, err := e.Extract("Heavy.cs", src); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
