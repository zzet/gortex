package analysis

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

// Leave the semantic manager unset: no language server or compiler supplies
// missing edges.
func indexImpactSource(t *testing.T, reg *parser.Registry, file, source string) *graph.Graph {
	t.Helper()
	return indexImpactFiles(t, reg, map[string]string{file: source})
}

func indexImpactFiles(t *testing.T, reg *parser.Registry, files map[string]string) *graph.Graph {
	t.Helper()
	root := t.TempDir()
	for file, source := range files {
		path := filepath.Join(root, file)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(source), 0o600))
	}
	g := graph.New()
	idx := indexer.New(g, reg, config.IndexConfig{Workers: 1}, zap.NewNop())
	_, err := idx.IndexCtx(t.Context(), root)
	require.NoError(t, err)
	return g
}

// A reduced CI selector: the seven declarations call one another and return
// values from shared helpers. Only RunSelect calls into the set from outside.
func TestImpactFromSourceSelectorBatch(t *testing.T) {
	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	g := indexImpactSource(t, reg, "selector.go", `package selector
type Planner struct{}
type Graph struct{}

func failure() error { return nil }
func unrelated() error { return failure() }

func (p *Planner) Discover(root string) error {
	err := failure()
	if root == "" { return failure() }
	return err
}
func ordinaryChange(path string) bool { return path != "" }
func ordinaryDocumentationPath(path string) bool { return ordinaryChange(path) }
func (g Graph) validateDocumentation(root, path string) bool {
	return root != "" && ordinaryDocumentationPath(path)
}
func (p *Planner) documentationInputs(root, path string) bool {
	return Graph{}.validateDocumentation(root, path)
}
func (g Graph) Select(root, path string) bool { return ordinaryChange(path) }
func (p *Planner) Plan(root, path string) error {
	if p.documentationInputs(root, path) && (Graph{}).Select(root, path) {
		return p.Discover(root)
	}
	return failure()
}
func RunSelect(p *Planner) error { return p.Plan(".", "README.md") }
`)
	const file = "selector.go::"
	seeds := []string{
		file + "Planner.Discover", file + "Graph.Select", file + "Planner.Plan",
		file + "Planner.documentationInputs", file + "Graph.validateDocumentation",
		file + "ordinaryDocumentationPath", file + "ordinaryChange",
	}
	for _, path := range []string{"live", "lazy", "sqlite", "published"} {
		t.Run(path, func(t *testing.T) {
			r := impactTestReader(t, path, g, seeds)
			single := AnalyzeImpactContext(t.Context(), r, seeds[:1], nil, nil)
			require.Equal(t, []string{file + "Planner.Plan"}, idSet(single.ByDepth[1]))

			batch := AnalyzeImpactContext(t.Context(), r, seeds, nil, nil)
			require.Equal(t, []string{file + "RunSelect"}, idSet(batch.ByDepth[1]))
			require.Equal(t, 1, batch.TotalAffected)
			require.False(t, batch.LowerBound, batch.Summary)
			require.Equal(t, RiskLow, batch.Risk)
		})
	}
}

type signatureImpactWant struct {
	seed        string
	typedOwners []string // one occurrence per parameter
	direct      []string // ordinary, scored rows
	inferred    []string // terminal signature users
	independent string   // an additional reference from the callable itself
	risk        RiskLevel
}

func checkSignatureImpact(t *testing.T, g *graph.Graph, want signatureImpactWant) {
	t.Helper()
	require.NotNil(t, g.GetNode(want.seed))
	// Check the index, not just the answer: a missing type edge or a
	// separate owner reference must not let a broken signature path pass.
	var owners, independent []string
	for _, e := range g.GetInEdges(want.seed) {
		if slices.Contains(want.typedOwners, e.From) {
			require.Equal(t, graph.EdgeReferences, e.Kind)
			independent = append(independent, e.From)
		}
		if e.Kind != graph.EdgeTypedAs {
			continue
		}
		param := g.GetNode(e.From)
		require.NotNil(t, param)
		require.Equal(t, graph.KindParam, param.Kind)
		require.Equal(t, graph.OriginASTInferred, e.Origin)
		for _, edge := range g.GetOutEdges(param.ID) {
			if edge.Kind == graph.EdgeParamOf {
				owners = append(owners, edge.To)
			}
		}
	}
	require.ElementsMatch(t, want.typedOwners, owners, "inferred typed_as → %s via param_of", want.seed)
	if want.independent == "" {
		require.Empty(t, independent)
	} else {
		require.Equal(t, []string{want.independent}, independent)
		// Isolate the typed_as path when the language also emits a direct
		// owner reference. Without that reference only an inference remains.
		r := &hidingImpactReader{Reader: g, store: g, hidden: want.independent}
		got := AnalyzeImpactContext(t.Context(), r, []string{want.seed}, nil, nil)
		checkSignatureRows(t, got, signatureImpactWant{inferred: []string{want.independent}, risk: RiskLow})
	}

	seeds := []string{want.seed}
	// The in-memory publication must run last so earlier paths stay cold.
	for _, path := range []string{"live", "lazy", "filtered", "sqlite", "sqlite-published", "published"} {
		t.Run(path, func(t *testing.T) {
			r := signatureReader(t, path, g, seeds)
			got := AnalyzeImpactContext(t.Context(), r, seeds, nil, nil)
			checkSignatureRows(t, got, want)
		})
	}
}

func checkSignatureRows(t *testing.T, got *ImpactResult, want signatureImpactWant) {
	t.Helper()
	require.ElementsMatch(t, want.direct, idSet(got.ScoredAtDepth(1)), got.Summary)
	require.Equal(t, len(want.direct), got.ScoredTotal(), got.Summary)
	require.Equal(t, len(want.inferred), got.InferredCount, got.Summary)
	require.Equal(t, len(want.direct)+len(want.inferred), got.TotalAffected, got.Summary)
	require.Len(t, got.ByDepth[1], got.TotalAffected, got.Summary)
	var inferred []string
	for i, row := range got.ByDepth[1] {
		require.Equal(t, i >= len(want.direct), row.InferredParameterType, row.ID)
		if row.InferredParameterType {
			require.Equal(t, "INFERRED", row.ConfidenceLabel, row.ID)
			inferred = append(inferred, row.ID)
		}
	}
	require.ElementsMatch(t, want.inferred, inferred, got.Summary)
	require.True(t, slices.IsSorted(inferred), got.Summary)
	require.Equal(t, len(want.inferred) > 0, got.UnverifiedParameterType, got.Summary)
	require.False(t, got.LowerBound, got.Summary)
	require.False(t, got.Truncated, got.Summary)
	require.Empty(t, got.Boundaries, got.Summary)
	require.Equal(t, want.risk, got.Risk, got.Summary)
	require.NotContains(t, got.Summary, "lower bound")
	if len(want.inferred) > 0 {
		require.Contains(t, got.Summary, fmt.Sprintf("%d inferred", len(want.inferred)))
	}
}

func TestImpactFromSourceParameterTypes(t *testing.T) {
	reg := parser.NewRegistry()
	reg.Register(languages.NewJavaExtractor())
	reg.Register(languages.NewKotlinExtractor())
	reg.Register(languages.NewCSharpExtractor())
	reg.Register(languages.NewTypeScriptExtractor())
	reg.Register(languages.NewPythonExtractor())
	reg.Register(languages.NewRustExtractor())
	reg.Register(languages.NewGoExtractor())

	for _, tc := range []struct {
		file, source string
		want         signatureImpactWant
	}{
		{"Users.java", `package local;
class Controller { void save(User before, User after) {} }
class Remote { void save(vendor.User value) {} }
class Generic<User> { void save(User value) {} }
class Method { <User> void save(User value) {} }
class User {}
`, signatureImpactWant{
			seed: "Users.java::User",
			typedOwners: []string{"Users.java::Controller.save", "Users.java::Controller.save",
				"Users.java::Remote.save", "Users.java::Generic.save", "Users.java::Method.save"},
			direct: []string{"Users.java::Controller.save"}, risk: RiskLow,
		}},
		{"Nested.java", `class Outer {
  static class User {}
  void save(User value) {}
}
`, signatureImpactWant{
			seed: "Nested.java::User", typedOwners: []string{"Nested.java::Outer.save"},
			inferred: []string{"Nested.java::Outer.save"}, risk: RiskLow,
		}},
		{"users.kt", `class User
fun save(user: User) {}
`, signatureImpactWant{
			seed: "users.kt::User", typedOwners: []string{"users.kt::save"},
			inferred: []string{"users.kt::save"}, risk: RiskLow,
		}},
		{"Users.cs", `class User {}
class Controller { public void Save(User value) {} }
class Generic { public void Ignore<User>(User value) {} }
`, signatureImpactWant{
			seed: "Users.cs::User", typedOwners: []string{"Users.cs::Controller.Save", "Users.cs::Generic.Ignore"},
			inferred: []string{"Users.cs::Controller.Save"}, risk: RiskLow,
		}},
		{"wrapped.ts", `import * as vendor from "vendor";
export interface User { id: number }
function batch(...users: User[]) {}
function nullable(user: User | null) {}
function patch(user?: Partial<User>) {}
function remote(user: vendor.User) {}
function echo<User>(user: Partial<User>) {}
class Box<User> { save(users: User[]) {} }
`, signatureImpactWant{
			seed: "wrapped.ts::User",
			typedOwners: []string{"wrapped.ts::batch", "wrapped.ts::nullable", "wrapped.ts::patch",
				"wrapped.ts::remote", "wrapped.ts::echo", "wrapped.ts::Box.save"},
			direct: []string{"wrapped.ts::batch", "wrapped.ts::nullable", "wrapped.ts::patch"}, risk: RiskMedium,
		}},
		{"qualified.ts", `interface User { id: number }
function unknown(value: Partial<other.User>) {}
`, signatureImpactWant{
			seed: "qualified.ts::User", typedOwners: []string{"qualified.ts::unknown"},
			inferred: []string{"qualified.ts::unknown"}, risk: RiskLow,
		}},
		{"optional.py", `from typing import Optional
class User:
    pass

def save(value: Optional[User]):
    pass
`, signatureImpactWant{
			seed: "optional.py::User", typedOwners: []string{"optional.py::save"},
			independent: "optional.py::save", direct: []string{"optional.py::save"}, risk: RiskLow,
		}},
		{"option.rs", `struct User;
fn save(value: Option<&User>) {}
`, signatureImpactWant{
			seed: "option.rs::User", typedOwners: []string{"option.rs::save"},
			inferred: []string{"option.rs::save"}, risk: RiskLow,
		}},
		{"plain.go", `package local
type User struct{}
func Save(value User) {}
`, signatureImpactWant{
			seed: "plain.go::User", typedOwners: []string{"plain.go::Save"},
			independent: "plain.go::Save", direct: []string{"plain.go::Save"}, risk: RiskLow,
		}},
		{"pointer.go", `package local
type User struct{}
func Save(value *User) {}
`, signatureImpactWant{
			seed: "pointer.go::User", typedOwners: []string{"pointer.go::Save"},
			inferred: []string{"pointer.go::Save"}, risk: RiskLow,
		}},
		{"qualified.go", `package local
import "net/http"
type Request struct{}
func Serve(value *http.Request) {}
`, signatureImpactWant{
			seed: "qualified.go::Request", typedOwners: []string{"qualified.go::Serve"},
			risk: RiskLow,
		}},
	} {
		t.Run(tc.file, func(t *testing.T) {
			checkSignatureImpact(t, indexImpactSource(t, reg, tc.file, tc.source), tc.want)
		})
	}
}

func TestImpactFromSourceImportedParameterType(t *testing.T) {
	reg := parser.NewRegistry()
	reg.Register(languages.NewTypeScriptExtractor())
	g := indexImpactFiles(t, reg, map[string]string{
		"model.ts": `export interface User { id: number }
function local(user: User) {}
`,
		"api.ts": `import { User } from "./model";
export function save(user: User) {}
`,
	})
	checkSignatureImpact(t, g, signatureImpactWant{
		seed: "model.ts::User", typedOwners: []string{"model.ts::local", "api.ts::save"},
		direct: []string{"model.ts::local"}, inferred: []string{"api.ts::save"}, risk: RiskLow,
	})
}

func TestImpactFromSourceCrossFileParameterExclusions(t *testing.T) {
	reg := parser.NewRegistry()
	reg.Register(languages.NewJavaExtractor())
	reg.Register(languages.NewGoExtractor())
	reg.Register(languages.NewTypeScriptExtractor())
	t.Run("go", func(t *testing.T) {
		g := indexImpactFiles(t, reg, map[string]string{
			"model.go": "package local\ntype Request struct{}\n",
			"handlers.go": `package local
import web "net/http"
func Handle(before, after *Request) {}
func Call() { Handle(nil, nil) }
func Remote(req *web.Request) {}
func Shadow[Request any](req *Request) {}
type Box[T any] struct{}
func (b Box[Request]) Store(req *Request) {}
`,
		})
		require.True(t, slices.ContainsFunc(g.GetInEdges("handlers.go::Handle"), func(e *graph.Edge) bool {
			return e.Kind == graph.EdgeCalls && e.From == "handlers.go::Call"
		}), "a real caller must not be followed from the inferred owner")
		checkSignatureImpact(t, g, signatureImpactWant{
			seed: "model.go::Request",
			typedOwners: []string{"handlers.go::Handle", "handlers.go::Handle", "handlers.go::Remote",
				"handlers.go::Shadow", "handlers.go::Box[Request].Store"},
			inferred: []string{"handlers.go::Handle"}, risk: RiskLow,
		})
	})
	t.Run("java", func(t *testing.T) {
		g := indexImpactFiles(t, reg, map[string]string{
			"User.java": "package local; class User {}\n",
			"Controller.java": `package local;
class Controller { void save(local.User value) {} }
class Remote { void save(vendor.User value) {} }
class Generic<User> { void save(User value) {} }
`,
		})
		checkSignatureImpact(t, g, signatureImpactWant{
			seed:        "User.java::User",
			typedOwners: []string{"Controller.java::Controller.save", "Controller.java::Remote.save", "Controller.java::Generic.save"},
			inferred:    []string{"Controller.java::Controller.save"}, risk: RiskLow,
		})
	})
	t.Run("typescript", func(t *testing.T) {
		g := indexImpactFiles(t, reg, map[string]string{
			"model.ts": "export interface User { id: number }\n",
			"api.ts": `import * as model from "./model";
export function save(value: model.User) {}
export function echo<User>(value: Partial<User>) {}
class Box<User> { save(values: User[]) {} }
`,
		})
		checkSignatureImpact(t, g, signatureImpactWant{
			seed: "model.ts::User", typedOwners: []string{"api.ts::save", "api.ts::echo", "api.ts::Box.save"},
			inferred: []string{"api.ts::save"}, risk: RiskLow,
		})
	})
}

func TestImpactFromSourceGoPackageEvidence(t *testing.T) {
	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	g := indexImpactFiles(t, reg, map[string]string{
		"go.mod":   "module example.com/foo\n",
		"model.go": "package foo\ntype User struct{}\n",
		"remote.go": `package foo
import "os/user"
func Remote(u *user.User) {}
`,
		"generate.go": `//go:build ignore

package main
import "example.com/foo"
func Generate(u *foo.User) {}
func main() {}
`,
		"external_test.go": `package foo_test
import "example.com/foo"
func Check(u *foo.User) {}
`,
	})
	legacy := withoutImpactNodeMeta(g, graph.MetaGoPackage)
	want := signatureImpactWant{
		seed:        "model.go::User",
		typedOwners: []string{"remote.go::Remote", "generate.go::Generate", "external_test.go::Check"},
		inferred:    []string{"generate.go::Generate", "external_test.go::Check"}, risk: RiskLow,
	}
	checkSignatureImpact(t, g, want)
	t.Run("legacy", func(t *testing.T) {
		// Without package clauses even Remote cannot be ruled out.
		want.inferred = want.typedOwners
		checkSignatureImpact(t, legacy, want)
	})
}

func withoutImpactNodeMeta(indexed *graph.Graph, key string) *graph.Graph {
	nodes := indexed.AllNodes()
	for i, node := range nodes {
		if _, ok := node.Meta[key]; ok {
			old := *node
			old.Meta = maps.Clone(node.Meta)
			delete(old.Meta, key)
			nodes[i] = &old
		}
	}
	legacy := graph.New()
	legacy.AddBatch(nodes, indexed.AllEdges())
	return legacy
}

func TestImpactFromSourceBeforeParameterEvidence(t *testing.T) {
	reg := parser.NewRegistry()
	reg.Register(languages.NewTypeScriptExtractor())
	indexed := indexImpactSource(t, reg, "legacy.ts", `interface User { id: number }
function plain(value: User) {}
function wrapped(value: User[]) {}
function shadow<User>(value: User) {}
`)
	// Raw annotations and owner generics survive, but syntax proof for the wrapped type is unavailable.
	legacy := withoutImpactNodeMeta(indexed, graph.MetaParamTypeRefs)
	checkSignatureImpact(t, legacy, signatureImpactWant{
		seed: "legacy.ts::User", typedOwners: []string{"legacy.ts::plain", "legacy.ts::wrapped", "legacy.ts::shadow"},
		direct: []string{"legacy.ts::plain"}, inferred: []string{"legacy.ts::wrapped"}, risk: RiskLow,
	})
}

func TestImpactFromSourceThirtyControllers(t *testing.T) {
	reg := parser.NewRegistry()
	reg.Register(languages.NewJavaExtractor())
	var controllers strings.Builder
	var owners []string
	for i := range 30 {
		fmt.Fprintf(&controllers, "class Controller%d { void save(User value) {} }\n", i)
		owners = append(owners, fmt.Sprintf("Controllers.java::Controller%d.save", i))
	}
	t.Run("same-file", func(t *testing.T) {
		g := indexImpactSource(t, reg, "Controllers.java", "class User {}\n"+controllers.String())
		checkSignatureImpact(t, g, signatureImpactWant{
			seed: "Controllers.java::User", typedOwners: owners, direct: owners, risk: RiskCritical,
		})
	})
	t.Run("cross-file", func(t *testing.T) {
		g := indexImpactFiles(t, reg, map[string]string{
			"User.java": "class User {}\n", "Controllers.java": controllers.String(),
		})
		checkSignatureImpact(t, g, signatureImpactWant{
			seed: "User.java::User", typedOwners: owners, inferred: owners, risk: RiskLow,
		})
	})
}

func TestImpactFromSourceWithoutSemanticEnrichment(t *testing.T) {
	reg := parser.NewRegistry()
	reg.Register(languages.NewTypeScriptExtractor())
	reg.Register(languages.NewRustExtractor())
	reg.Register(languages.NewPythonExtractor())
	reg.Register(languages.NewJavaExtractor())
	reg.Register(languages.NewCSharpExtractor())

	type expectation struct {
		seed     string
		direct   []string
		dispatch bool
	}
	for _, tc := range []struct {
		file   string
		source string
		checks []expectation
	}{
		{"wide.ts", `
function wide(
  a: number, b: number, c: number, d: number, e: number,
  f: number, g: number, h: number, i: number, j: number,
  k: number, l: number, m: number, n: number, o: number,
  p: number, q: number, r: number, s: number, t: number
) {
  const sum = a + t;
  return sum;
}
function run() { return wide(1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20); }
`, []expectation{{seed: "wide", direct: []string{"run"}}}},
		{"users.ts", `
interface User { id: number }
function save(before: User, after: User) { return before.id !== after.id; }
function tag<T>(user: User, label: T) { return label; }
function echo<User>(value: User) { return value; }
`, []expectation{{seed: "User", direct: []string{"save", "tag"}}}},
		{"screen.tsx", `
interface ButtonProps { onClick: () => void }
function Button(props: ButtonProps) { return <button onClick={props.onClick} />; }
function notify() {}
function Screen() { return <Button onClick={() => notify()} />; }
`, []expectation{
			{seed: "ButtonProps", direct: []string{"Button"}},
			{seed: "Button", direct: []string{"Screen"}},
			{seed: "notify", direct: []string{"Screen"}},
		}},
		{"users.rs", `
struct User { id: u64 }
fn save(user: &User) -> u64 { user.id }
fn echo<User>(value: &User) { let _ = value; }
`, []expectation{{seed: "User", direct: []string{"save"}}}},
		{"store.rs", `
trait Store { fn read(&self) -> u32; }
struct Disk;
struct Memory;
impl Store for Disk { fn read(&self) -> u32 { 1 } }
impl Store for Memory { fn read(&self) -> u32 { 2 } }
`, []expectation{
			{seed: "Store.read", direct: []string{"Disk.read", "Memory.read"}},
			{seed: "Disk.read", dispatch: true},
		}},
		{"users.py", `
import vendor
class User:
    pass

def save(user: User):
    pass

def remote(user: vendor.User):
    pass
`, []expectation{{seed: "User", direct: []string{"save"}}}},
		{"Store.java", `
interface Store { int read(); }
class Disk implements Store { public int read() { return 1; } }
class Memory implements Store { public int read() { return 2; } }
`, []expectation{{seed: "Store", direct: []string{"Disk", "Memory"}}}},
		{"Store.cs", `
interface IStore { int Read(); }
class Disk : IStore { public int Read() => 1; }
class Memory : IStore { public int Read() => 2; }
`, []expectation{{seed: "IStore", direct: []string{"Disk", "Memory"}}}},
	} {
		t.Run(tc.file, func(t *testing.T) {
			g := indexImpactSource(t, reg, tc.file, tc.source)
			prefix := tc.file + "::"
			if tc.file == "wide.ts" {
				// A parser that stops emitting parameters must not pass the noise test.
				params := 0
				for _, e := range g.GetInEdges(prefix + "wide") {
					if e.Kind == graph.EdgeParamOf {
						params++
					}
				}
				require.Equal(t, 20, params)
			}
			seeds := make([]string, len(tc.checks))
			for i, check := range tc.checks {
				seeds[i] = prefix + check.seed
				require.NotNil(t, g.GetNode(seeds[i]), seeds[i])
			}
			// Publish last so the lazy path cannot accidentally use the cache.
			for _, path := range []string{"live", "lazy", "sqlite", "published"} {
				t.Run(path, func(t *testing.T) {
					r := impactTestReader(t, path, g, seeds)
					for i, check := range tc.checks {
						t.Run(check.seed, func(t *testing.T) {
							got := AnalyzeImpactContext(t.Context(), r, seeds[i:i+1], nil, nil)
							var want []string
							for _, name := range check.direct {
								want = append(want, prefix+name)
							}
							require.ElementsMatch(t, want, idSet(got.ByDepth[1]), got.Summary)
							require.False(t, got.Truncated, got.Summary)
							require.Equal(t, check.dispatch, got.LowerBound, got.Summary)
							if check.dispatch {
								require.Equal(t, RiskMedium, got.Risk)
								require.Len(t, got.Boundaries, 1)
								require.Equal(t, string(graph.EdgeOverrides), got.Boundaries[0].EdgeKind)
							}
							if tc.file == "wide.ts" {
								require.Equal(t, 1, got.TotalAffected)
								require.Equal(t, RiskLow, got.Risk)
							}
						})
					}
				})
			}
		})
	}
}
