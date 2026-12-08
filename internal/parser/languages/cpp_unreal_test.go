package languages

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

// cppTypesByName extracts src and returns its type nodes keyed by name.
func cppTypesByName(t *testing.T, path, src string) (map[string]*graph.Node, []*graph.Edge) {
	t.Helper()
	result, err := NewCppExtractor().Extract(path, []byte(src))
	require.NoError(t, err)
	types := map[string]*graph.Node{}
	for _, n := range nodesOfKind(result.Nodes, graph.KindType) {
		types[n.Name] = n
	}
	return types, result.Edges
}

func assertCppType(t *testing.T, types map[string]*graph.Node, name, flavor string, start, end int) {
	t.Helper()
	require.Contains(t, types, name)
	assert.Equal(t, flavor, types[name].Meta["type_flavor"], name)
	assert.Equal(t, start, types[name].StartLine, name+" start")
	assert.Equal(t, end, types[name].EndLine, name+" end")
}

func cppMemberOwners(edges []*graph.Edge) map[string]string {
	owners := map[string]string{}
	for _, edge := range edgesOfKind(edges, graph.EdgeMemberOf) {
		owners[edge.From] = edge.To
	}
	return owners
}

func TestCppExtractor_UnrealClassWithReflectionMacros(t *testing.T) {
	src := `#pragma once
#include "CoreMinimal.h"
#include "Shooter.generated.h"

class UHealthComponent;

UCLASS(Abstract, Blueprintable, meta = (ShortTooltip = "Base (shared) character"))
class SHOOTER_API AShooterCharacter : public ACharacterBase, public IDamageable, public ITeamMember
{
	GENERATED_BODY()
	UFUNCTION(BlueprintCallable, Category = "Shooter|Health")
	float GetHealth() const;

	UPROPERTY(EditDefaultsOnly, BlueprintReadOnly, Category = "Shooter",
		meta = (AllowPrivateAccess = "true", ClampMin = "0.0", UIMin = "0.0"))
	UHealthComponent* Health;

public:
	UFUNCTION(BlueprintPure)
	bool IsAlive() const { return Alive; }

	UE_DEPRECATED(5.1, "Use IsAlive() instead (it is cheaper)")
	bool IsDead() const { return !Alive; }

	virtual void Reset() PURE_VIRTUAL(AShooterCharacter::Reset, );

private:
	bool Alive = true;
};
`
	types, edges := cppTypesByName(t, "Shooter.h", src)
	assert.NotContains(t, types, "SHOOTER_API")
	assertCppType(t, types, "AShooterCharacter", "class", 8, 29)
	assert.Equal(t, "ACharacterBase", types["AShooterCharacter"].Meta["scope_parent"])
	// The forward declaration of another class stays as it was.
	assertCppType(t, types, "UHealthComponent", "class", 5, 5)

	owners := cppMemberOwners(edges)
	assert.Equal(t, "Shooter.h::AShooterCharacter", owners["Shooter.h::AShooterCharacter.IsAlive"])
	assert.Equal(t, "Shooter.h::AShooterCharacter", owners["Shooter.h::AShooterCharacter.IsDead"])

	var typedAs []string
	for _, edge := range edgesOfKind(edges, graph.EdgeTypedAs) {
		if edge.From == "Shooter.h::AShooterCharacter" {
			typedAs = append(typedAs, edge.To)
		}
	}
	assert.Contains(t, typedAs, "unresolved::UHealthComponent", "the UPROPERTY member keeps its type-use edge")
}

// GENERATED_BODY() followed straight by a UFUNCTION member, with no access
// specifier between them, used to drop the class.
func TestCppExtractor_UnrealGeneratedBodyBeforeMember(t *testing.T) {
	src := `UCLASS(MinimalAPI)
class UShooterStatics : public UShooterLibraryBase
{
	GENERATED_UCLASS_BODY()
	UFUNCTION(BlueprintPure, Category = "Game", meta = (WorldContext = "Context"))
	static ENGINE_API class AMatchState* FindMatchState(const UObject* Context);

	UFUNCTION(BlueprintCallable)
	static ENGINE_API int32 Count() { return 0; }
};
`
	types, edges := cppTypesByName(t, "Statics.h", src)
	assertCppType(t, types, "UShooterStatics", "class", 2, 10)
	assert.NotContains(t, types, "ENGINE_API")
	assert.NotContains(t, types, "AMatchState", "an elaborated return type declares no type")
	assert.Equal(t, "Statics.h::UShooterStatics", cppMemberOwners(edges)["Statics.h::UShooterStatics.Count"])
}

// A header that forward-declares a class before defining it keeps the
// definition: its span, its base and its members.
func TestCppExtractor_ForwardDeclarationThenDefinition(t *testing.T) {
	src := `class APawnBase;
class AController;

UCLASS(config = Game, BlueprintType)
class APawnBase : public AActorBase
{
	GENERATED_BODY()
public:
	int32 Id() const { return 1; }
};

struct FHit;
struct FHit
{
	int32 Item = 0;
};
`
	types, edges := cppTypesByName(t, "PawnBase.h", src)
	assertCppType(t, types, "APawnBase", "class", 5, 10)
	assert.Equal(t, "AActorBase", types["APawnBase"].Meta["scope_parent"])
	assertCppType(t, types, "AController", "class", 2, 2)
	assertCppType(t, types, "FHit", "struct", 13, 16)
	assert.Equal(t, "PawnBase.h::APawnBase", cppMemberOwners(edges)["PawnBase.h::APawnBase.Id"])

	defines := 0
	for _, edge := range edgesOfKind(edges, graph.EdgeDefines) {
		if edge.To == "PawnBase.h::APawnBase" {
			defines++
			assert.Equal(t, 5, edge.Line)
		}
	}
	assert.Equal(t, 1, defines, "one node and one defines edge per type")
}

func TestCppExtractor_UnrealStructEnumAndInterface(t *testing.T) {
	src := `USTRUCT(BlueprintType)
struct SHOOTER_API FWeaponStats
{
	GENERATED_BODY()

	UPROPERTY(EditAnywhere, meta = (ClampMin = "1"))
	int32 Ammo = 30;
};

UENUM(BlueprintType)
enum class EFireMode : uint8
{
	Single UMETA(DisplayName = "Single (semi)"),
	Burst UMETA(DisplayName = "Burst"),
	Auto UMETA(Hidden)
};

UINTERFACE(MinimalAPI, Blueprintable)
class UDamageable : public UInterface
{
	GENERATED_BODY()
};

class SHOOTER_API IDamageable
{
	GENERATED_BODY()

public:
	UFUNCTION(BlueprintNativeEvent)
	void TakeHit(UPARAM(ref) FWeaponStats& Stats);

	virtual bool CanBeHit() const { return true; }
};
`
	types, edges := cppTypesByName(t, "Weapon.h", src)
	assert.NotContains(t, types, "SHOOTER_API")
	assertCppType(t, types, "FWeaponStats", "struct", 2, 8)
	assertCppType(t, types, "EFireMode", "enum", 11, 16)
	assertCppType(t, types, "UDamageable", "class", 19, 22)
	assertCppType(t, types, "IDamageable", "class", 24, 33)
	assert.Equal(t, "Weapon.h::IDamageable", cppMemberOwners(edges)["Weapon.h::IDamageable.CanBeHit"])
}

func TestCppExtractor_UnrealDelegates(t *testing.T) {
	src := `#pragma once
#include "Health.generated.h"

DECLARE_DYNAMIC_MULTICAST_DELEGATE_TwoParams(FOnHealthChanged, float, OldHealth,
	float, NewHealth);
DECLARE_DELEGATE_RetVal_OneParam(TMap<FName, int32>, FGetCounts, int32);
DECLARE_EVENT_OneParam(UHealthComponent, FOnDied, AActor*);
DECLARE_DELEGATE(FOnReset)

UCLASS()
class UHealthComponent : public UActorComponent
{
	GENERATED_BODY()
	DECLARE_MULTICAST_DELEGATE_OneParam(FOnHit, float);
public:
	UPROPERTY(BlueprintAssignable)
	FOnHealthChanged OnHealthChanged;
};
`
	types, _ := cppTypesByName(t, "Health.h", src)
	assertCppType(t, types, "FOnHealthChanged", "delegate", 4, 5)
	assertCppType(t, types, "FGetCounts", "delegate", 6, 6)
	assertCppType(t, types, "FOnDied", "delegate", 7, 7)
	assertCppType(t, types, "FOnReset", "delegate", 8, 8)
	assertCppType(t, types, "FOnHit", "delegate", 14, 14)
	assertCppType(t, types, "UHealthComponent", "class", 11, 18)
	assert.NotContains(t, types, "TMap")
	assert.NotContains(t, types, "UHealthComponent.FOnHit")
}

// Outside Unreal code an export macro is blanked only in a class head it
// cannot be anything else in: followed by a name and then a base clause or
// final. This is the multi-base shape #1683's first fix missed.
func TestCppExtractor_ExportMacroWithSeveralBases(t *testing.T) {
	src := `class MYGAME_API ATwo : public ABase, public IFoo
{
public:
    void Tick(float Dt);
};
struct MYGAME_API FTwo : public FBase, public FOther
{
    int X;
};
class MYGAME_API
    AWrapped final : public ABase, public IFoo, public IBar
{
};
class MYGAME_API AFinal final
{
};
enum class MYGAME_API EOrigin { Loading, Unloading };
class AOuter
{
public:
	struct MYGAME_API FNested // body on the next lines
	{
#if WITH_TESTS
		int Value;
#endif
	};
};
`
	types, _ := cppTypesByName(t, "Two.h", src)
	assert.NotContains(t, types, "MYGAME_API")
	assertCppType(t, types, "ATwo", "class", 1, 5)
	assertCppType(t, types, "FTwo", "struct", 6, 9)
	assertCppType(t, types, "AWrapped", "class", 10, 13)
	assertCppType(t, types, "AFinal", "class", 14, 16)
	assertCppType(t, types, "EOrigin", "enum", 17, 17)
	assertCppType(t, types, "FNested", "struct", 21, 26)
}

// Export macros that do not end in _API (Qt, CMake GenerateExportHeader)
// follow the same head rule.
func TestCppExtractor_OtherExportMacroHeads(t *testing.T) {
	src := `class MYLIB_EXPORT Widget {
public:
  int size() { return 1; }
};
class Q_CORE_EXPORT QThing : public QBase, public QOther
{
};
struct DLLEXPORT Plain final {};
class EXPORTED_FLAG value{1};
class MYLIB_EXPORT NextLine
{
};
struct MYLIB_API NextStruct
{
  int x;
};
`
	types, _ := cppTypesByName(t, "widget.hpp", src)
	assertCppType(t, types, "Widget", "class", 1, 4)
	assertCppType(t, types, "QThing", "class", 5, 7)
	assertCppType(t, types, "Plain", "struct", 8, 8)
	assertCppType(t, types, "NextLine", "class", 10, 12)
	assertCppType(t, types, "NextStruct", "struct", 13, 16)
	assert.NotContains(t, types, "MYLIB_API")
	assert.NotContains(t, types, "MYLIB_EXPORT")
	assert.NotContains(t, types, "Q_CORE_EXPORT")
	assert.NotContains(t, types, "value")
}

// In an Unreal file only MODULE_API names are blanked wherever they start a
// declaration. An all-caps name with EXPORT in it can be a real type, so it
// is blanked only in a class head.
func TestScanCppMacros_UnrealKeepsExportTypeNames(t *testing.T) {
	src := []byte(`#include "Exports.generated.h"
int32 CountExports(const IMAGE_EXPORT_DIRECTORY* Dir)
{
	IMAGE_EXPORT_DIRECTORY Copy = *Dir;
	return Copy.NumberOfNames;
}
class MYLIB_EXPORT FWidget : public FBase
{
};
class ENGINE_API AThing : public AActor
{
};
`)
	scan := scanCppMacros(src)
	require.NotNil(t, scan.masked)
	lines := bytes.Split(scan.masked, []byte("\n"))
	assert.Equal(t, "int32 CountExports(const IMAGE_EXPORT_DIRECTORY* Dir)", string(lines[1]))
	assert.Equal(t, "\tIMAGE_EXPORT_DIRECTORY Copy = *Dir;", string(lines[3]))
	assert.Equal(t, "class              FWidget : public FBase", string(lines[6]))
	assert.Equal(t, "class            AThing : public AActor", string(lines[9]))

	types, _ := cppTypesByName(t, "Exports.h", string(src))
	assertCppType(t, types, "FWidget", "class", 7, 9)
	assertCppType(t, types, "AThing", "class", 10, 12)
	assert.NotContains(t, types, "IMAGE_EXPORT_DIRECTORY")
}

// Macro names in comments, literals and preprocessor lines are left alone,
// and so is an invocation whose argument list never closes.
func TestScanCppMacros_SkipsCommentsLiteralsAndDirectives(t *testing.T) {
	src := []byte(`#define UCLASS(...) \
	UPROPERTY(x)
// UCLASS() in a line comment
/* UFUNCTION() in a block comment */
const char* A = "UCLASS(";
const char* B = R"x(UFUNCTION()")x";
int C = 1'000;
UCLASS(meta = (Tip = "a ) b", Other = ')'))
class UOne : public UObject { GENERATED_BODY() };
UPROPERTY(Broken
`)
	scan := scanCppMacros(src)
	require.NotNil(t, scan.masked)
	require.Len(t, scan.masked, len(src))
	for i := range src {
		if src[i] == '\n' {
			require.Equal(t, byte('\n'), scan.masked[i], "line breaks stay at %d", i)
		}
	}
	lines := bytes.Split(scan.masked, []byte("\n"))
	assert.Equal(t, "#define UCLASS(...) \\", string(lines[0]))
	assert.Equal(t, "\tUPROPERTY(x)", string(lines[1]))
	assert.Equal(t, "// UCLASS() in a line comment", string(lines[2]))
	assert.Equal(t, "/* UFUNCTION() in a block comment */", string(lines[3]))
	assert.Equal(t, `const char* A = "UCLASS(";`, string(lines[4]))
	assert.Equal(t, `const char* B = R"x(UFUNCTION()")x";`, string(lines[5]))
	assert.Equal(t, "int C = 1'000;", string(lines[6]))
	assert.Equal(t, "", string(bytes.TrimSpace(lines[7])))
	assert.Equal(t, "class UOne : public UObject {                  };", string(lines[8]))
	assert.Equal(t, "UPROPERTY(Broken", string(lines[9]))

	result, err := NewCppExtractor().Extract("One.h", src)
	require.NoError(t, err)
	var macros []string
	for _, n := range nodesOfKind(result.Nodes, graph.KindMacro) {
		macros = append(macros, n.Name)
	}
	assert.Contains(t, macros, "UCLASS", "the macro definition itself is still indexed")
}

// Files without an Unreal marker keep their bytes, apart from the export
// macro head rule.
func TestScanCppMacros_PlainFilesUntouched(t *testing.T) {
	for _, src := range []string{
		"class Widget { public: int UPROPERTY; };\n",
		"int FORCEINLINE = 1;\n",
		"class NORMAL_API value{1};\nclass NORMAL_API make_normal();\n",
	} {
		assert.Nil(t, scanCppMacros([]byte(src)).masked, src)
	}
}

func TestMaskCppMacros_UserList(t *testing.T) {
	src := []byte("class MYLIB_EXPORT Widget {\n  MYLIB_ATTR(cold, \"x)\") int f();\n};\nint MYLIB_EXPORT_COUNT = 1; // MYLIB_EXPORT\n")
	masked := MaskCppMacros(src, []string{"MYLIB_EXPORT", "MYLIB_ATTR()", " "})
	require.Len(t, masked, len(src))
	assert.Equal(t, "class              Widget {\n                         int f();\n};\nint MYLIB_EXPORT_COUNT = 1; // MYLIB_EXPORT\n", string(masked))

	masked = MaskCppMacros(src, []string{"*_EXPORT", "MYLIB_A*"})
	assert.Equal(t, "class              Widget {\n                         int f();\n};\nint MYLIB_EXPORT_COUNT = 1; // MYLIB_EXPORT\n", string(masked))

	assert.Nil(t, MaskCppMacros(src, nil))
	assert.Nil(t, MaskCppMacros(src, []string{"OTHER"}))
	assert.Nil(t, MaskCppMacros(src, []string{"*", "not a name"}))
}

func TestCppExtractor_EmptyUnrealHeader(t *testing.T) {
	types, _ := cppTypesByName(t, "Empty.h", "#pragma once\n#include \"Empty.generated.h\"\n")
	assert.Empty(t, types)
}

// Only a specifier that stands alone declares a type. One that is the type of
// a variable, member, parameter or return value only refers to it.
func TestCppExtractor_ElaboratedTypeUsesDeclareNothing(t *testing.T) {
	src := `class A;
namespace n { class B; }
struct S { class C; class D* d; };
void f(class E* e);
template<class T> class F;
class H* make();
struct I x;
`
	types, _ := cppTypesByName(t, "elab.h", src)
	for _, name := range []string{"A", "B", "S", "C", "F"} {
		assert.Contains(t, types, name)
	}
	for _, name := range []string{"D", "E", "H", "I"} {
		assert.NotContains(t, types, name)
	}

	guarded := `#ifndef GUARDED_H
#define GUARDED_H
class A;
#ifdef WITH_B
class B;
#elif defined(WITH_C)
class C;
#else
class D;
#endif
#if 0
class E* make();
#endif
#endif
`
	types, _ = cppTypesByName(t, "guarded.h", guarded)
	for _, name := range []string{"A", "B", "C", "D"} {
		assert.Contains(t, types, name)
	}
	assert.NotContains(t, types, "E")
}

// A CustomThunk body ends with P_NATIVE_END and no semicolon; the macro
// closes the block P_NATIVE_BEGIN opened.
func TestCppExtractor_UnrealCustomThunk(t *testing.T) {
	src := `UCLASS(MinimalAPI)
class UPairLibrary : public UPairLibraryBase
{
	GENERATED_BODY()
public:
	DECLARE_FUNCTION(execSwap)
	{
		P_FINISH;
		P_NATIVE_BEGIN;
		SwapPair();
		P_NATIVE_END

	}

	int32 Count() const { return 2; }
};
`
	types, edges := cppTypesByName(t, "PairLibrary.h", src)
	assertCppType(t, types, "UPairLibrary", "class", 2, 16)
	assert.Equal(t, "PairLibrary.h::UPairLibrary", cppMemberOwners(edges)["PairLibrary.h::UPairLibrary.Count"])
}

func BenchmarkCppExtractorUnreal(b *testing.B) {
	src := []byte(`#pragma once
#include "Bench.generated.h"

DECLARE_DYNAMIC_MULTICAST_DELEGATE_OneParam(FOnBenchChanged, float, Value);

UCLASS(Blueprintable, meta = (ShortTooltip = "Bench"))
class BENCH_API ABenchActor : public ABenchBase, public IBenchFirst, public IBenchSecond
{
	GENERATED_BODY()
	UFUNCTION(BlueprintCallable, Category = "Bench")
	float GetValue() const { return Value; }

	UPROPERTY(EditAnywhere, meta = (ClampMin = "0", ToolTip = "value (x)"))
	float Value = 0.f;

	UFUNCTION(BlueprintCallable)
	static BENCH_API class ABenchActor* Find(const UObject* Context);
};
`)
	src = bytes.Repeat(src, 20)
	e := NewCppExtractor()
	b.SetBytes(int64(len(src)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = e.Extract("Bench.h", src)
	}
}

// An argument list that does not close within maxCppMacroArgsLen bytes is
// treated as unclosed, so malformed input cannot make the scan quadratic.
func TestScanCppMacros_ArgumentListCap(t *testing.T) {
	long := "UPROPERTY(meta = (ToolTip = \"" + strings.Repeat("x", maxCppMacroArgsLen) + "\"))\nint32 A;\n"
	scan := scanCppMacros([]byte("#include \"A.generated.h\"\n" + long))
	assert.Nil(t, scan.masked, "an over-long argument list is left alone")

	ok := "UPROPERTY(meta = (ToolTip = \"" + strings.Repeat("x", 2048) + "\"))\nint32 A;\n"
	scan = scanCppMacros([]byte("#include \"A.generated.h\"\n" + ok))
	require.NotNil(t, scan.masked)
	assert.True(t, strings.HasSuffix(string(scan.masked), "\nint32 A;\n"))
	assert.Equal(t, "", strings.TrimSpace(strings.Split(string(scan.masked), "\n")[1]))
}

func BenchmarkScanCppMacrosUnclosed(b *testing.B) {
	src := []byte("#include \"A.generated.h\"\n" + strings.Repeat("UPROPERTY(\n", 20000))
	b.SetBytes(int64(len(src)))
	for b.Loop() {
		scanCppMacros(src)
	}
}
