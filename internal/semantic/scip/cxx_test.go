package scip

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

func TestParseCxxSymbol(t *testing.T) {
	cases := []struct {
		symbol string
		want   cxxSymbol
		ok     bool
	}{
		{"cxx . . $ ABH1CharacterBase#", cxxSymbol{name: "ABH1CharacterBase", suffix: '#'}, true},
		{"cxx . . $ ABH1CharacterBase#OnDeathStarted(a0d34a269893e286).",
			cxxSymbol{owner: "ABH1CharacterBase", name: "OnDeathStarted", suffix: '('}, true},
		{"cxx . . $ UE/Math/TVector#Size(49f6e7a06ebc5aa8).",
			cxxSymbol{namespace: "UE::Math", owner: "TVector", name: "Size", suffix: '('}, true},
		{"cxx . . $ ABH1CharacterBase#`operator new`(d3ae1967ce9cc5c7).",
			cxxSymbol{owner: "ABH1CharacterBase", name: "operator new", suffix: '('}, true},
		{"cxx . . $ ABH1CharacterBase#HealthComponent.", cxxSymbol{owner: "ABH1CharacterBase", name: "HealthComponent", suffix: '.'}, true},
		{"cxx . . $ LogBH1Character.", cxxSymbol{name: "LogBH1Character", suffix: '.'}, true},
		{"cxx . . $ `unrealengine/Engine/Source/Runtime/CoreUObject/Public/UObject/ObjectMacros.h:779:9`!",
			cxxSymbol{name: "unrealengine/Engine/Source/Runtime/CoreUObject/Public/UObject/ObjectMacros.h:779:9", suffix: '!'}, true},
		// A file, a local, a member of a function: nothing the graph names.
		{"cxx . . $ `<file>/bh1/Source/BountyHunter/Character/BH1CharacterBase.h`/", cxxSymbol{}, false},
		{"local 17", cxxSymbol{}, false},
		{"cxx . . $ F#run(1a).Local#", cxxSymbol{}, false},
		{"cxx . . $ F#run(1a).(x)", cxxSymbol{}, false},
	}
	for _, tc := range cases {
		got, ok := parseCxxSymbol(tc.symbol)
		assert.Equal(t, tc.ok, ok, tc.symbol)
		if tc.ok {
			assert.Equal(t, tc.want, got, tc.symbol)
		}
	}
}

func TestIndexerArgsOutputPlaceholder(t *testing.T) {
	assert.Equal(t, []string{"index", "--output", "/tmp/x/index.scip"},
		indexerArgs([]string{"index"}, "/tmp/x/index.scip"),
		"without a placeholder --output is appended")
	assert.Equal(t, []string{"--compdb-path=/w/cdb.json", "--index-output-path=/tmp/x/index.scip"},
		indexerArgs([]string{"--compdb-path=/w/cdb.json", "--index-output-path={output}"}, "/tmp/x/index.scip"),
		"a placeholder is substituted and --output is not appended")
}

// TestEnrichFromIndexCxx imports a scip-clang shaped index for a game module
// whose character class derives from an engine class, and pins what each
// part of it becomes in the graph:
//
//   - the class lists its whole ancestry, and only the direct base becomes an
//     "extends" edge;
//   - an overriding method's relationship becomes an "overrides" edge, to a
//     base method that is defined in another repository's .cpp file the index
//     never compiled;
//   - a call to that engine method binds to the engine node by name, owner and
//     kind, and a call to an overloaded engine method binds to nothing;
//   - the class body declaring its own method does not make the class call it;
//   - the GENERATED_BODY typedef inside the class, and the file symbol on
//     line 1, map to no node;
//   - a class the extractor named after its export macro still binds, by the
//     line its node starts on.
func TestEnrichFromIndexCxx(t *testing.T) {
	p := NewProvider("scip-clang", nil, []string{"cpp"}, 120, zap.NewNop())

	const (
		header       = "game/Source/Char.h"
		source       = "game/Source/Char.cpp"
		classNode    = header + "::AGameChar"
		tickNode     = source + "::AGameChar.Tick"
		helperNode   = source + "::AGameChar.Helper"
		engineHeader = "engine/Character.h"
		engineCpp    = "engine/Character.cpp"
		engineClass  = engineHeader + "::ACharacter"
		engineTick   = engineCpp + "::ACharacter.Tick"
		engineJump   = engineCpp + "::ACharacter.Jump"
		engineMoveA  = engineCpp + "::ACharacter.Move"
		engineMoveB  = engineCpp + "::ACharacter.Move_L40"
		pawnClass    = "engine/Pawn.h::APawn"
		heroHeader   = "game/Source/Hero.h"
		heroNode     = heroHeader + "::GAME_API"
		heroSym      = "cxx . . $ AHero#"

		classSym    = "cxx . . $ AGameChar#"
		superSym    = "cxx . . $ AGameChar#Super#"
		tickSym     = "cxx . . $ AGameChar#Tick(aa)."
		helperSym   = "cxx . . $ AGameChar#Helper(bb)."
		fileSym     = "cxx . . $ `<file>/Source/Char.h`/"
		charSym     = "cxx . . $ ACharacter#"
		pawnSym     = "cxx . . $ APawn#"
		objectSym   = "cxx . . $ UObject#"
		charTickSym = "cxx . . $ ACharacter#Tick(aa)."
		charJumpSym = "cxx . . $ ACharacter#Jump(cc)."
		charMoveSym = "cxx . . $ ACharacter#Move(dd)."
	)

	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: "game/Source/Char.h", Kind: graph.KindFile, Name: "Char.h", FilePath: header, StartLine: 1, EndLine: 30, Language: "cpp", RepoPrefix: "game"},
		{ID: classNode, Kind: graph.KindType, Name: "AGameChar", FilePath: header, StartLine: 3, EndLine: 20, Language: "cpp", RepoPrefix: "game"},
		{ID: tickNode, Kind: graph.KindMethod, Name: "Tick", FilePath: source, StartLine: 5, EndLine: 12, Language: "cpp", RepoPrefix: "game",
			Meta: map[string]any{"receiver": "AGameChar"}},
		{ID: helperNode, Kind: graph.KindMethod, Name: "Helper", FilePath: source, StartLine: 14, EndLine: 16, Language: "cpp", RepoPrefix: "game",
			Meta: map[string]any{"receiver": "AGameChar"}},
		// The engine repository: tree-sitter nodes only, nothing compiled.
		{ID: engineClass, Kind: graph.KindType, Name: "ACharacter", FilePath: engineHeader, StartLine: 10, EndLine: 90, Language: "cpp", RepoPrefix: "engine"},
		{ID: engineHeader + "::ACharacter_fwd", Kind: graph.KindType, Name: "ACharacter", FilePath: "engine/Other.h", StartLine: 4, EndLine: 4, Language: "cpp", RepoPrefix: "engine"},
		{ID: pawnClass, Kind: graph.KindType, Name: "APawn", FilePath: "engine/Pawn.h", StartLine: 10, EndLine: 80, Language: "cpp", RepoPrefix: "engine"},
		{ID: engineTick, Kind: graph.KindMethod, Name: "Tick", FilePath: engineCpp, StartLine: 10, EndLine: 20, Language: "cpp", RepoPrefix: "engine",
			Meta: map[string]any{"receiver": "ACharacter"}},
		{ID: engineJump, Kind: graph.KindMethod, Name: "Jump", FilePath: engineCpp, StartLine: 22, EndLine: 30, Language: "cpp", RepoPrefix: "engine",
			Meta: map[string]any{"receiver": "ACharacter"}},
		{ID: engineMoveA, Kind: graph.KindMethod, Name: "Move", FilePath: engineCpp, StartLine: 32, EndLine: 38, Language: "cpp", RepoPrefix: "engine",
			Meta: map[string]any{"receiver": "ACharacter"}},
		{ID: engineMoveB, Kind: graph.KindMethod, Name: "Move", FilePath: engineCpp, StartLine: 40, EndLine: 46, Language: "cpp", RepoPrefix: "engine",
			Meta: map[string]any{"receiver": "ACharacter"}},
		// The extractor named this class after its export macro, on one line.
		{ID: heroNode, Kind: graph.KindType, Name: "GAME_API", FilePath: heroHeader, StartLine: 5, EndLine: 5, Language: "cpp", RepoPrefix: "game"},
		// Another class's Tick in the game: a name alone must not bind to it.
		{ID: "game/Source/Other.cpp::AOther.Tick", Kind: graph.KindMethod, Name: "Tick", FilePath: "game/Source/Other.cpp", StartLine: 3, EndLine: 9, Language: "cpp", RepoPrefix: "game",
			Meta: map[string]any{"receiver": "AOther"}},
	}, nil)

	def := func(line int, symbol string) SCIPOccurrence {
		return SCIPOccurrence{Range: []int32{int32(line - 1), 0, 1}, Symbol: symbol, SymbolRoles: 1}
	}
	ref := func(line int, symbol string) SCIPOccurrence {
		return SCIPOccurrence{Range: []int32{int32(line - 1), 0, 1}, Symbol: symbol}
	}
	impl := func(symbols ...string) []SCIPRelationship {
		out := make([]SCIPRelationship, 0, len(symbols))
		for _, s := range symbols {
			out = append(out, SCIPRelationship{Symbol: s, IsImplementation: true})
		}
		return out
	}
	index := &SCIPIndex{
		Documents: []SCIPDocument{
			{
				RelativePath: "Source/Char.h",
				Occurrences: []SCIPOccurrence{
					def(1, fileSym),
					def(3, classSym),
					ref(3, charSym),
					def(4, superSym), // GENERATED_BODY() line inside the class
					ref(8, tickSym),  // in-class declaration of the override
				},
				Symbols: []SCIPSymbolInfo{
					{Symbol: classSym, Relationships: impl(charSym, pawnSym, objectSym)},
				},
			},
			{
				RelativePath: "Source/Hero.h",
				Occurrences:  []SCIPOccurrence{def(5, heroSym)},
				Symbols: []SCIPSymbolInfo{
					{Symbol: heroSym, Relationships: impl(classSym, charSym, pawnSym, objectSym)},
				},
			},
			{
				RelativePath: "Source/Char.cpp",
				Occurrences: []SCIPOccurrence{
					ref(1, fileSym), // #include "Char.h"
					def(5, tickSym),
					ref(7, charTickSym), // Super::Tick()
					ref(8, charJumpSym),
					ref(9, charMoveSym), // overloaded in the engine
					ref(10, superSym),
					def(14, helperSym),
				},
				Symbols: []SCIPSymbolInfo{
					{Symbol: tickSym, Relationships: []SCIPRelationship{{Symbol: charTickSym, IsImplementation: true, IsReference: true}}},
				},
			},
		},
		ExternalSymbols: []SCIPSymbolInfo{
			{Symbol: charSym, Relationships: impl(pawnSym, objectSym)},
			{Symbol: pawnSym, Relationships: impl(objectSym)},
		},
	}

	result := p.enrichFromIndexScoped(g, index, "game", "/repo/game")
	require.NotNil(t, result)

	out := func(from string, kind graph.EdgeKind) []string {
		var to []string
		for _, e := range g.GetOutEdges(from) {
			if e.Kind == kind {
				to = append(to, e.To)
			}
		}
		return to
	}
	assert.Equal(t, []string{engineClass}, out(classNode, graph.EdgeExtends),
		"only the direct base, and the multi-line engine class rather than its forward declaration")
	assert.Empty(t, out(classNode, graph.EdgeImplements), "C++ inheritance is not an implements edge")
	assert.Equal(t, []string{classNode}, out(heroNode, graph.EdgeExtends),
		"a class node named after its export macro still takes the class's bases, direct only")
	assert.Equal(t, []string{engineTick}, out(tickNode, graph.EdgeOverrides),
		"the override binds to the engine method the index never defined")
	assert.ElementsMatch(t, []string{engineTick, engineJump}, out(tickNode, graph.EdgeCalls),
		"calls into the engine bind by owner and name; the overloaded Move binds to nothing")
	assert.Empty(t, out(classNode, graph.EdgeCalls), "the class body declaring Tick is not a call")
	for _, e := range g.GetOutEdges(tickNode) {
		assert.NotEqual(t, classNode, e.To, "Super is a typedef, not the class itself")
	}
	assert.Empty(t, g.GetInEdges("game/Source/Other.cpp::AOther.Tick"), "another class's Tick is untouched")
}

// TestResolveCxxExternalSymbolsNamesakes covers the namesakes the cross-repo
// lookup has to refuse: a method of a class name that two libraries define,
// and a free function whose namesake lives in another namespace.
func TestResolveCxxExternalSymbolsNamesakes(t *testing.T) {
	const (
		coreArray  = "engine/Core/Array.h::TArray"
		chaosArray = "engine/Chaos/Array.h::TArray"
		chaosNum   = "engine/Chaos/Array.h::TArray.Num"
		testEnsure = "engine/Tests/AssertTest.cpp::EnsureFailed"
		basicLog   = "engine/Logging/Log.cpp::BasicLog"
		exitReq    = "engine/CoreGlobals.h::IsEngineExitRequested"

		numSym     = "cxx . . $ TArray#Num(aa)."
		ensureSym  = "cxx . . $ UE/Assert/Private/EnsureFailed(bb)."
		logSym     = "cxx . . $ UE/Logging/Private/BasicLog(cc)."
		exitSym    = "cxx . . $ IsEngineExitRequested(dd)."
		otherLogNS = "cxx . . $ UE/Other/BasicLog(ee)."
		isValidSym = "cxx . . $ IsValid(ff)."
		testLocal  = "game/Tests/MinimapTest.cpp::IsValid"
	)
	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: coreArray, Kind: graph.KindType, Name: "TArray", FilePath: "engine/Core/Array.h", StartLine: 700, EndLine: 1200, Language: "cpp", RepoPrefix: "engine"},
		{ID: chaosArray, Kind: graph.KindType, Name: "TArray", FilePath: "engine/Chaos/Array.h", StartLine: 12, EndLine: 51, Language: "cpp", RepoPrefix: "engine"},
		// Only the Chaos class has a method node for Num.
		{ID: chaosNum, Kind: graph.KindMethod, Name: "Num", FilePath: "engine/Chaos/Array.h", StartLine: 31, EndLine: 34, Language: "cpp", RepoPrefix: "engine",
			Meta: map[string]any{"receiver": "TArray"}},
		{ID: testEnsure, Kind: graph.KindFunction, Name: "EnsureFailed", FilePath: "engine/Tests/AssertTest.cpp", StartLine: 15, EndLine: 18, Language: "cpp", RepoPrefix: "engine"},
		{ID: basicLog, Kind: graph.KindFunction, Name: "BasicLog", FilePath: "engine/Logging/Log.cpp", StartLine: 40, EndLine: 60, Language: "cpp", RepoPrefix: "engine",
			Meta: map[string]any{"scope_ns": "UE::Logging::Private"}},
		{ID: exitReq, Kind: graph.KindFunction, Name: "IsEngineExitRequested", FilePath: "engine/CoreGlobals.h", StartLine: 300, EndLine: 303, Language: "cpp", RepoPrefix: "engine"},
		// A test's namespace-local helper; the global IsValid has no node.
		{ID: testLocal, Kind: graph.KindFunction, Name: "IsValid", FilePath: "game/Tests/MinimapTest.cpp", StartLine: 20, EndLine: 23, Language: "cpp", RepoPrefix: "game",
			Meta: map[string]any{"scope_ns": "MinimapTestLocal"}},
	}, nil)

	got := resolveCxxExternalSymbols(g, []string{numSym, ensureSym, logSym, exitSym, otherLogNS, isValidSym})
	ids := make(map[string]string, len(got))
	for symbol, n := range got {
		ids[symbol] = n.ID
	}
	assert.Equal(t, map[string]string{logSym: basicLog, exitSym: exitReq}, ids,
		"TArray is defined twice, so its Num binds to nothing; a namespaced function does not bind to a global "+
			"namesake or one in another namespace, nor a global one to a namespaced namesake; a namespaced and a "+
			"global function each bind to their own")
}

// TestResolveCxxExternalTypeNamespaces covers how a type symbol's namespace
// meets a node's scope_ns: a global symbol refuses a namespaced namesake,
// which no longer makes the global node ambiguous, and a namespaced symbol
// still binds to a node that records no namespace, as every struct node does.
func TestResolveCxxExternalTypeNamespaces(t *testing.T) {
	const (
		pluginClient = "engine/Plugins/Anim/ViewportClient.h::FViewportClient"
		globalName   = "engine/CoreUObject/PackageName.h::FPackageName"
		pluginName   = "engine/Plugins/Tool/PackageName.h::FPackageName"
		logData      = "engine/Core/LogMacros.h::FStaticBasicLogDynamicData"

		clientSym  = "cxx . . $ FViewportClient#"
		nameSym    = "cxx . . $ FPackageName#"
		logDataSym = "cxx . . $ UE/Logging/Private/FStaticBasicLogDynamicData#"
	)
	g := graph.New()
	g.AddBatch([]*graph.Node{
		// The global FViewportClient has no node; only a plugin's namesake does.
		{ID: pluginClient, Kind: graph.KindType, Name: "FViewportClient", FilePath: "engine/Plugins/Anim/ViewportClient.h", StartLine: 18, EndLine: 61, Language: "cpp", RepoPrefix: "engine",
			Meta: map[string]any{"type_flavor": "class", "scope_ns": "UE::Anim::Editor"}},
		{ID: globalName, Kind: graph.KindType, Name: "FPackageName", FilePath: "engine/CoreUObject/PackageName.h", StartLine: 40, EndLine: 900, Language: "cpp", RepoPrefix: "engine",
			Meta: map[string]any{"type_flavor": "class"}},
		{ID: pluginName, Kind: graph.KindType, Name: "FPackageName", FilePath: "engine/Plugins/Tool/PackageName.h", StartLine: 10, EndLine: 30, Language: "cpp", RepoPrefix: "engine",
			Meta: map[string]any{"type_flavor": "class", "scope_ns": "UE::Tool"}},
		// A struct node never records its namespace.
		{ID: logData, Kind: graph.KindType, Name: "FStaticBasicLogDynamicData", FilePath: "engine/Core/LogMacros.h", StartLine: 123, EndLine: 128, Language: "cpp", RepoPrefix: "engine",
			Meta: map[string]any{"type_flavor": "struct"}},
	}, nil)

	got := resolveCxxExternalSymbols(g, []string{clientSym, nameSym, logDataSym})
	ids := make(map[string]string, len(got))
	for symbol, n := range got {
		ids[symbol] = n.ID
	}
	assert.Equal(t, map[string]string{nameSym: globalName, logDataSym: logData}, ids,
		"a global type does not bind to a namespaced namesake, and so binds to the one global node; "+
			"a namespaced type binds to a node with no recorded namespace")
}
