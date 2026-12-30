package languages

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestObjCExtractor_Basics(t *testing.T) {
	src := []byte(`#import <Foundation/Foundation.h>
#import "Helper.h"

@interface Greeter : NSObject
- (void)greet:(NSString *)name;
+ (instancetype)sharedInstance;
@end

@implementation Greeter
- (void)greet:(NSString *)name {
    NSLog(@"hi %@", name);
}
+ (instancetype)sharedInstance {
    return nil;
}
@end

static int helper(int x) {
    return x + 1;
}
`)
	e := NewObjCExtractor()
	require.Equal(t, "objc", e.Language())

	res, err := e.Extract("greet.m", src)
	require.NoError(t, err)

	var gotGreeter, gotGreetSel, gotShared, gotHelper bool
	for _, n := range res.Nodes {
		switch n.Name {
		case "Greeter":
			gotGreeter = true
		case "greet:":
			gotGreetSel = true
		case "sharedInstance":
			gotShared = true
		case "helper":
			gotHelper = true
		}
	}
	var gotImport bool
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeImports && ed.To == "unresolved::import::Foundation/Foundation.h" {
			gotImport = true
		}
	}
	assert.True(t, gotGreeter)
	assert.True(t, gotGreetSel)
	assert.True(t, gotShared)
	assert.True(t, gotHelper)
	assert.True(t, gotImport)
}

func TestObjCExtractor_EmptyInput(t *testing.T) {
	res, err := NewObjCExtractor().Extract("e.m", []byte(""))
	require.NoError(t, err)
	require.Len(t, res.Nodes, 1)
	assert.Equal(t, graph.KindFile, res.Nodes[0].Kind)
}

// TestObjcPropertyTypeAndReceiver is part of the C11 set: an @property is a
// fully-attributed field — carrying its declared type and owning class.
func TestObjcPropertyTypeAndReceiver(t *testing.T) {
	src := []byte("@interface Widget : NSObject\n" +
		"@property (nonatomic, strong) NSString *title;\n" +
		"@property NSInteger count;\n" +
		"@end\n")
	res, err := NewObjCExtractor().Extract("W.m", src)
	require.NoError(t, err)
	byName := map[string]*graph.Node{}
	for _, n := range res.Nodes {
		if n.Kind == graph.KindField {
			byName[n.Name] = n
		}
	}
	require.NotNil(t, byName["title"])
	assert.Equal(t, "NSString", byName["title"].Meta["field_type"])
	assert.Equal(t, "W.m::Widget", byName["title"].Meta["receiver"])
	require.NotNil(t, byName["count"])
	assert.Equal(t, "NSInteger", byName["count"].Meta["field_type"])
}

func TestObjCExtractor_SelectorFnValue(t *testing.T) {
	const objc = `@implementation Widget
- (void)doThing:(id)arg { }
- (void)tap {
    [self performSelector:@selector(doThing:)];
}
@end
`
	res, err := NewObjCExtractor().Extract("Widget.m", []byte(objc))
	require.NoError(t, err)

	var found *graph.Edge
	for _, e := range res.Edges {
		if e.Meta == nil {
			continue
		}
		if v, _ := e.Meta["via"].(string); v != "callback_candidate" {
			continue
		}
		if name, _ := e.Meta["fn_value_name"].(string); name == "doThing:" {
			found = e
		}
	}
	require.NotNil(t, found, "@selector(doThing:) should capture doThing: as a function value")
	assert.Equal(t, "Widget.m::tap", found.From, "captured in the enclosing method")
	assert.Equal(t, "selector", found.Meta["fn_ref_form"])
}

func TestObjCExtractor_ProtocolConformance(t *testing.T) {
	const objc = `@interface Widget : NSObject <Drawable, Tappable>
@end
`
	res, err := NewObjCExtractor().Extract("Widget.h", []byte(objc))
	require.NoError(t, err)
	var cls *graph.Node
	for _, n := range res.Nodes {
		if n.Name == "Widget" && n.Kind == graph.KindType {
			cls = n
		}
	}
	require.NotNil(t, cls, "interface Widget should be extracted")
	require.NotNil(t, cls.Meta, "Widget should carry conformance meta")
	assert.Equal(t, "Drawable,Tappable", cls.Meta["objc_protocols"])

	implemented := map[string]bool{}
	for _, e := range res.Edges {
		if e.Kind == graph.EdgeImplements && e.From == "Widget.h::Widget" {
			implemented[e.To] = true
		}
	}
	assert.Equal(t, map[string]bool{"unresolved::Drawable": true, "unresolved::Tappable": true}, implemented,
		"each adopted protocol is a declared implements edge; the superclass is not")
}

// TestObjCExtractor_ProtocolListBesideGenerics: a declaration line can carry
// the class's type parameters and the superclass's generic arguments in angle
// brackets too; only the adopted-protocol list names protocols.
func TestObjCExtractor_ProtocolListBesideGenerics(t *testing.T) {
	for _, c := range []struct{ decl, want string }{
		{"@interface Items : NSArray<NSString *> <Starter>", "Starter"},
		{"@interface Items : NSArray<NSString *>", ""},
		{"@interface Pairs : NSDictionary<NSString *, id> <Starter, Stopper>", "Starter,Stopper"},
		{"@interface Box<ObjectType> : NSObject <Starter>", "Starter"},
		{"@interface Box<ObjectType> : Base<ObjectType>", ""},
		{"@interface Ids : NSArray<id>", ""},
		{"@interface Nested : NSArray<NSArray<NSString *> *> <Starter>", "Starter"},
		{"@interface Widget : NSObject<Drawable>", "Drawable"},
		{"@interface Widget () <Tappable>", "Tappable"},
		{"@interface Widget (Cat) <Tappable>", "Tappable"},
		{"@interface Client <Actual> // <Other>", "Actual"},
		{"@interface Client : NSObject <Actual> /* <Other> */", "Actual"},
		{"@interface Client : NSObject /* <Other> */ <Actual>", "Actual"},
		{"@interface Client : NSObject <Actual> /* <Other> continues", "Actual"},
		{"@interface Client : NSObject // <Other>", ""},
		// A header may run over several lines: the list read through its `>`.
		{"@interface Client : NSObject <\n    First,\n    Second\n>", "First,Second"},
		{"@interface Client : NSObject <\r\n    First,\r\n    Second\r\n>", "First,Second"},
		{"@interface Client : NSObject\n    <First, Second>", "First,Second"},
		{"@interface Client : NSObject <First, // the first\n    Second /* the second */>", "First,Second"},
		{"@interface Box<\n    ObjectType\n> : NSObject <Starter>", "Starter"},
		// The header ends where the declaration's body begins.
		{"@interface Client : NSObject\n- (void)run; // <Other>", ""},
		{"@interface Client : NSObject\n@property id<Other> other;", ""},
		{"@interface Client : NSObject {\n    id<Other> other;\n}", ""},
	} {
		src := []byte(c.decl + "\n@end\n")
		name := objcInterfaceRe.FindSubmatchIndex(src)
		require.NotNil(t, name, c.decl)
		assert.Equal(t, c.want, objcConformedProtocols(src, name[2]), c.decl)
	}
}

// TestObjCExtractor_ProtocolListIgnoresComments: a comment after the adopted
// protocols is not part of the declaration. Reading the last angle-bracket
// group on the line took the comment's `<Other>` for the protocol list, so the
// class implemented Other and lost Actual, though both protocols exist.
func TestObjCExtractor_ProtocolListIgnoresComments(t *testing.T) {
	const objc = `@protocol Actual
@end
@protocol Other
@end
@interface Client <Actual> // <Other>
@end
`
	res, err := NewObjCExtractor().Extract("Client.h", []byte(objc))
	require.NoError(t, err)
	var implemented []string
	for _, e := range res.Edges {
		if e.Kind == graph.EdgeImplements && e.From == "Client.h::Client" {
			implemented = append(implemented, e.To)
		}
	}
	require.Len(t, implemented, 1, "Client implements exactly one protocol: %v", implemented)
	assert.True(t, strings.HasSuffix(implemented[0], "Actual"), "Client implements %s, not Actual", implemented[0])
}

// TestObjCExtractor_MultilineProtocolList: Clang accepts an adopted-protocol
// list whose `<`, names and `>` sit on separate lines. Reading the declaration
// line alone found no closing `>`, so the class lost every conformance edge.
func TestObjCExtractor_MultilineProtocolList(t *testing.T) {
	const objc = `@protocol First
@end
@protocol Second
@end
@interface Client : NSObject <
    First,
    Second
>
- (void)run;
@end
`
	res, err := NewObjCExtractor().Extract("Client.h", []byte(objc))
	require.NoError(t, err)
	var implemented []string
	for _, e := range res.Edges {
		if e.Kind == graph.EdgeImplements && e.From == "Client.h::Client" {
			implemented = append(implemented, e.To)
		}
	}
	assert.ElementsMatch(t, []string{"unresolved::First", "unresolved::Second"}, implemented)
	for _, n := range res.Nodes {
		if n.ID == "Client.h::Client" {
			require.NotNil(t, n.Meta)
			assert.Equal(t, "First,Second", n.Meta["objc_protocols"])
		}
	}
}

// TestObjCExtractor_ProtocolConformanceAfterBlankLine: the interface regex's
// leading \s* starts its match on a preceding blank line, and reading the
// protocol list from there found only that empty line, so a class declared
// after a blank line lost both its conformance meta and its implements edges.
func TestObjCExtractor_ProtocolConformanceAfterBlankLine(t *testing.T) {
	const objc = "#import <Foundation/Foundation.h>\n\n@interface Widget : NSObject <Drawable>\n@end\n"
	res, err := NewObjCExtractor().Extract("Widget.h", []byte(objc))
	require.NoError(t, err)
	var cls *graph.Node
	for _, n := range res.Nodes {
		if n.Name == "Widget" && n.Kind == graph.KindType {
			cls = n
		}
	}
	require.NotNil(t, cls)
	require.NotNil(t, cls.Meta)
	assert.Equal(t, "Drawable", cls.Meta["objc_protocols"])
	found := false
	for _, e := range res.Edges {
		if e.Kind == graph.EdgeImplements && e.From == "Widget.h::Widget" && e.To == "unresolved::Drawable" {
			found = true
		}
	}
	assert.True(t, found, "the adopted protocol is a declared implements edge")
}

func TestObjCExtractor_SameMethodInTwoImplementations(t *testing.T) {
	const src = `@interface A : NSObject
- (void)run;
@end

@implementation A
- (void)run {
    [self first];
}
@end

@implementation B
- (void)run {
    [self second];
}
@end
`
	res, err := NewObjCExtractor().Extract("a.m", []byte(src))
	require.NoError(t, err)

	var methods []string
	for _, n := range res.Nodes {
		if n.Kind == graph.KindMethod {
			methods = append(methods, n.ID)
		}
	}
	require.Len(t, methods, 2)
	assert.Equal(t, "a.m::run", methods[0])
	assert.Contains(t, methods[1], "a.m::run_L")

	calls := map[string][]string{}
	for _, e := range res.Edges {
		if e.Kind == graph.EdgeReferences {
			calls[e.From] = append(calls[e.From], e.To)
		}
	}
	assert.Equal(t, []string{"unresolved::first"}, calls[methods[0]])
	assert.Equal(t, []string{"unresolved::second"}, calls[methods[1]])
}

func TestObjCExtractor_MethodNamedLikeItsClassKeepsOneNode(t *testing.T) {
	const src = `@implementation Widget
+ (instancetype)Widget {
    return nil;
}
@end
`
	res, err := NewObjCExtractor().Extract("a.m", []byte(src))
	require.NoError(t, err)

	var kinds []graph.NodeKind
	for _, n := range res.Nodes {
		if n.ID == "a.m::Widget" {
			kinds = append(kinds, n.Kind)
		}
	}
	assert.Equal(t, []graph.NodeKind{graph.KindType}, kinds)
}
