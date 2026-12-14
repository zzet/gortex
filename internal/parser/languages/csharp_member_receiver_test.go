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

// memberAccessRows renders every read and write edge into an
// `unresolved::*.<member>` stub as a sorted
// "<caller>:<line> <kind> <member> <receiver_type, or - when unstamped>"
// row. Whatever else an edge carries - another meta key, a confidence, an
// origin, a foreign file - is appended, so an edge that moved in any other
// way fails the comparison.
func memberAccessRows(edges []*graph.Edge, file string) string {
	var rows []string
	for _, ed := range edges {
		member, ok := strings.CutPrefix(ed.To, "unresolved::*.")
		if !ok || (ed.Kind != graph.EdgeReads && ed.Kind != graph.EdgeWrites) {
			continue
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
		_, caller, _ := strings.Cut(ed.From, "::")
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
// holds in a field. The chained read used to be dropped as an
// evidence-less inner link; it now exists and is typed, on the line its
// expression starts. The field's own reads and the call edges are as they
// were.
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
	})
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
		{"lambda parameter", `class S { Ctx db; object M() { return (Func<Other, object>)(db => db.Orders); } }`,
			"S.M:1 reads Orders -"},
		{"anonymous method parameter", `class S { Ctx db; object M() { return (Func<Other, object>)delegate(Other db) { return db.Orders; }; } }`,
			"S.M:1 reads Orders -"},
		{"local function parameter", `class S { Ctx db; object M() { object F(Other db) => db.Orders; return F(null); } }`,
			"S.M:1 reads Orders -"},
		{"foreach variable", `class S { Ctx db; void M(Other[] xs) { foreach (Other db in xs) { Use(db.Orders); } } }`,
			"S.M:1 reads Orders -"},
		{"pattern variable", `class S { Ctx db; object M(object o) { if (o is Other db) { return db.Orders; } return null; } }`,
			"S.M:1 reads Orders -"},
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
	})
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
	})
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
		// Text that only looks like a directive costs nothing.
		{"directive text in a string and in comments", "class S {\n    const string Msg = \"#ifdef\"; // #if DEBUG\n    /*\n#if X\n    */\n    Ctx db;\n    object M() => db.Orders;\n}",
			"S.M:7 reads Orders Ctx; S.M:7 reads db S"},
	})
}

// The indexer blanks directive lines before this extractor parses a .cs
// file and leaves CSharpBlankedDirectiveMark where each `#` stood. Such a
// source yields the symbols it would with a space there, and is left to
// the ladder that existed before, as the file it was made from is.
func TestCSharpExtractor_MemberReceiver_BlankedDirectives(t *testing.T) {
	blanked := func(src string, mark byte) string {
		lines := strings.Split(src, "\n")
		for i, line := range lines {
			if strings.HasPrefix(line, "#") {
				lines[i] = string(mark) + strings.Repeat(" ", len(line)-1)
			}
		}
		return strings.Join(lines, "\n")
	}
	const (
		deadField  = "class S(Ctx db) {\n#if NEVER_DEFINED\n    Other db = null;\n#endif\n    object M() => db.Orders;\n}"
		plainField = "class S {\n    Ctx db;\n#if DEBUG\n    int extra;\n#endif\n    object M() => db.Orders;\n}"
	)
	runMemberReceiverCases(t, []memberReceiverCase{
		{"field under a blanked dead branch beside a primary parameter", blanked(deadField, CSharpBlankedDirectiveMark),
			"S.M:5 reads Orders -; S.M:5 reads db S"},
		{"plain field in a file with blanked directives", blanked(plainField, CSharpBlankedDirectiveMark),
			"S.M:6 reads Orders -; S.M:6 reads db S"},
		// The same bytes with a space for the mark are an ordinary file.
		{"plain field beside lines of spaces", blanked(plainField, ' '),
			"S.M:6 reads Orders Ctx; S.M:6 reads db S"},
	})

	nodes := func(src string) []string {
		result, err := NewCSharpExtractor().Extract("Svc.cs", []byte(src))
		require.NoError(t, err)
		var rows []string
		for _, n := range result.Nodes {
			rows = append(rows, fmt.Sprintf("%s %s %d-%d", n.Kind, n.ID, n.StartLine, n.EndLine))
		}
		sort.Strings(rows)
		return rows
	}
	for _, src := range []string{deadField, plainField} {
		assert.Equal(t, nodes(blanked(src, ' ')), nodes(blanked(src, CSharpBlankedDirectiveMark)),
			"the mark is white space to the grammar:\n%s", src)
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
