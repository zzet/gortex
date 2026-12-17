package analysis

import (
	"os"
	"path/filepath"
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
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, file), []byte(source), 0o600))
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
