#!/usr/bin/env bash
# What the pass for functions passed by name sees in the saves of a worktree.
# Part 1: both branches merged, part 2: the release branch.
set -uo pipefail
[ -n "${ONE:-}" ] || { for p in 1 2; do ONE=1 PART=$p bash "$0"; done; exit 0; }
cd "$(git rev-parse --show-toplevel)" || exit 2
trees=(9a352178cd9fbb79fc02d5c07a4718e0224f74eb b74873218e0b62bff05cf88997c22863a04c3945)
names=(merged release)
tree=${trees[$((PART - 1))]}; name=${names[$((PART - 1))]}
git worktree add -q --detach "$RUNNER_TEMP/tree$PART" "$tree" || exit 2
cd "$RUNNER_TEMP/tree$PART" || exit 2
echo "tree $name $(git rev-parse HEAD)"
export CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing" GORTEX_TEST_DEEP=0
cat > internal/resolver/trace_values.go <<'GO'
package resolver

import (
	"fmt"
	"runtime"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// TraceRow prints a row of the function Run that has to do with the name Size.
func TraceRow(step string, e *graph.Edge) {
	if e != nil && strings.HasSuffix(e.FilePath, "app/user.go") && strings.HasSuffix(e.To, "Size") {
		fmt.Printf("PROBE   trace %s: %d %s > %s (%s) %v\n", step, e.Line, e.Kind, e.To, e.Origin, e.Meta)
	}
}

func TraceStack() string {
	pc := make([]uintptr, 14)
	frames := runtime.CallersFrames(pc[:runtime.Callers(3, pc)])
	var out []string
	for {
		f, more := frames.Next()
		out = append(out, f.Function[strings.LastIndex(f.Function, ".")+1:])
		if !more {
			return strings.Join(out, " < ")
		}
	}
}

func traceGate(step string, g graph.Store, candidates []*graph.Edge, prior *FnValuePrior, reused func(int) (int, bool)) {
	for i, e := range candidates {
		if name, _ := e.Meta[metaFnValueName].(string); name != "Size" || !strings.HasSuffix(e.FilePath, "app/user.go") {
			continue
		}
		var files []string
		if prior != nil {
			for f := range prior.Files {
				files = append(files, f)
			}
		}
		regs, again := reused(i)
		fmt.Printf("PROBE   trace gate %s: store %T prior files %v reused %v %d\n", step, g, files, again, regs)
		for _, out := range g.GetOutEdgesByNodeIDs([]string{e.From})[e.From] {
			TraceRow("  row now", out)
		}
	}
}
GO
python3 - <<'PY'
def put(p, pairs):
    s=open(p).read()
    for a, b in pairs:
        assert s.count(a)==1, (p, a, s.count(a)); s=s.replace(a, b)
    open(p,'w').write(s)
put('internal/resolver/fn_value_gate.go', [
    ('\tvar landed []*graph.Edge\n\tif prior != nil {\n', '\ttraceGate("in", g, candidates, prior, func(int) (int, bool) { return 0, false })\n\tvar landed []*graph.Edge\n\tif prior != nil {\n'),
    ('\t\tresolve := candidates[:0:0]\n', '\t\ttraceGate("prior", g, candidates, prior, func(i int) (int, bool) { regs, ok := reusable[i]; return len(regs), ok })\n\t\tresolve := candidates[:0:0]\n')])
put('internal/resolver/fn_value_prior.go', [
    ('\tp.Files[graphPath] = struct{}{}\n', '\tp.Files[graphPath] = struct{}{}\n\tif strings.HasSuffix(graphPath, "app/user.go") {\n\t\tfmt.Printf("PROBE   trace prior of user.go: %s\\n", TraceStack())\n\t}\n\tfor _, node := range nodes {\n\t\tif node != nil {\n\t\t\tfor _, edge := range outByNode[node.ID] {\n\t\t\t\tTraceRow("  row in the prior", edge)\n\t\t\t}\n\t\t}\n\t}\n')])
put('internal/indexer/member_links.go', [
    ('\t\tmoves = append(moves, graph.EdgeReindex{Edge: edge, OldTo: edge.To, OldKind: edge.Kind})\n', '\t\tresolver.TraceRow("  parked for an added field", edge)\n\t\tmoves = append(moves, graph.EdgeReindex{Edge: edge, OldTo: edge.To, OldKind: edge.Kind})\n'),
    ('\t"github.com/zzet/gortex/internal/graph"\n', '\t"github.com/zzet/gortex/internal/graph"\n\t"github.com/zzet/gortex/internal/resolver"\n')])
PY
cat > internal/indexer/probe_links_shared_test.go <<'GO'
package indexer

import (
	"context"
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
	"github.com/zzet/gortex/internal/search"
)

const probeGone = "-"

func probeRows(r graph.Reader, base string) string {
	var out []string
	for _, e := range r.AllEdges() {
		if e == nil || !strings.HasPrefix(strings.ToLower(filepath.Base(e.FilePath)), base) {
			continue
		}
		switch e.Kind {
		case graph.EdgeCalls, graph.EdgeImports, graph.EdgeReferences, graph.EdgeReads:
			out = append(out, fmt.Sprintf("%d %s %s (%s)", e.Line, e.Kind, e.To, e.Origin))
		}
	}
	slices.Sort(out)
	return strings.Join(slices.Compact(out), "; ")
}

func probeOpen(t *testing.T, name string, files map[string]string) (*MultiIndexer, graph.Store, string) {
	root := t.TempDir()
	for file, body := range files {
		path := filepath.Join(root, filepath.FromSlash(file))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	}
	store := builderOpenStore(t, name)
	repo := config.RepoEntry{Name: "app", Path: root, Workspace: "shared"}
	cfg := &config.GlobalConfig{Repos: []config.RepoEntry{repo}}
	cfg.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
	require.NoError(t, cfg.Save())
	manager, err := config.NewConfigManager(cfg.ConfigPath())
	require.NoError(t, err)
	mi := NewMultiIndexer(store, builderRegistry(), search.NewNull(), manager, zap.NewNop())
	t.Cleanup(func() { _ = mi.Close(context.Background()) })
	mi.BeginParallelBatch()
	require.NoError(t, mi.RunRepositoryTopologyBatch(t.Context(), func(ctx context.Context) error {
		_, err := mi.TrackRepoCtx(ctx, repo)
		return err
	}))
	require.NoError(t, mi.RunPreEnrichResolve(t.Context(), nil, nil))
	require.True(t, mi.RunDeferredPassesAllResult(t.Context()).CrossRepoComplete)
	mi.EndBatch()
	return mi, store, root
}

func TestProbeLinks(t *testing.T) {
	type files = map[string]string
	const (
		conf  = "pub struct Config {\n    pub v: u8,\n}\nimpl Config {\n    pub fn new() -> Self {\n        Config { v: 1 }\n    }\n    pub fn load(&self) -> u8 {\n        self.v\n    }\n}\n"
		cell  = "pub struct Cell;\nimpl Cell {\n    pub fn new() -> Self {\n        Cell\n    }\n"
		turn  = "    pub fn turn(&self) {}\n"
		tests = "}\nmod tests {\n    fn turn() {}\n}\n"
		cells = "pub fn go() {\n    cells()[0].turn();\n}\n"
		rect  = "class Rect:\n    def area(self, w):\n        return w\n"
		area  = "class Area:\n    def area(self, w):\n        return w\n"
		box   = "public class Box {\n    public int Go(int x) { return 1; }\n}\n"
		user  = "class User {\n    void One(Box b) {\n        b.Go(1);\n    }\n}\nclass Mine {\n    public int Go(int x) { return 9; }\n}\n"
		one   = "namespace Shop.One;\n\npublic class One {\n    public int Turn() { return 1; }\n}\n"
		two   = "namespace Shop.Two;\n\npublic class Two {\n    public int Turn() { return 2; }\n}\n"
		useCs = "namespace Shop.One;\n\npublic class Use {\n    int Run(One x) { return x.Turn(); }\n}\n"
		py    = "class Area:\n    def fold(self):\n        return 1\n\n\ndef plain():\n    return 2\n"
		pyUse = "\n\ndef use(a: Area):\n    a.fold()\n    Area().fold()\n    plain()\n"
		ring  = "package shapes\n\ntype Ring struct{}\n\nfunc (r Ring) Size() int { return 0 }\n"
		goBox = "package shapes\n\ntype Box struct{ Size int }\n\nfunc NewBox() *Box { return &Box{Size: 1} }\n"
		goApp = "package app\n\nimport \"example.test/shapes/pkg/shapes\"\n\nfunc Run(b *shapes.Box) int { return b.Size }\n"
	)
	for _, tc := range []struct {
		name  string
		files files
		steps []files
	}{
		{"rust method goes, function of the name", files{"src/lib.rs": "pub mod cell;\npub mod user;\n", "src/cell.rs": cell + turn + tests, "src/user.rs": cells},
			[]files{{"src/cell.rs": cell + tests}, {"src/cell.rs": cell + turn + tests}, {"src/cell.rs": cell + tests}, {"src/user.rs": cells + "// more\n"}}},
		{"rust another name, exported under the old one", files{"src/lib.rs": "pub mod a;\npub mod user;\npub use a::Config;\n", "src/a.rs": conf,
			"src/user.rs": "use crate::Config;\npub fn go(c: Config) {\n    c.load();\n    Config::new();\n    crate::Config::new();\n    Config::new().load();\n}\n"},
			[]files{{"src/a.rs": strings.ReplaceAll(conf, "Config", "Settings") + "impl Settings {\n    pub fn more(&self) {}\n}\n", "src/lib.rs": "pub mod a;\npub mod user;\npub use a::Settings as Config;\n"}}},
		{"rust trait method gets another signature", files{"src/lib.rs": "pub mod a;\npub mod x;\npub mod user;\n", "src/x.rs": "pub struct X;\n", "src/a.rs": "pub trait Parse { fn parse(&self); }\nimpl Parse for crate::x::X {\n    fn parse(&self) {}\n}\n",
			"src/user.rs": "use crate::a::Parse;\nuse crate::x::X;\npub fn go(x: X) {\n    x.parse();\n    build().parse();\n}\npub fn parse() {}\n"},
			[]files{{"src/a.rs": "pub trait Parse { fn parse(&self, deep: bool); }\nimpl Parse for crate::x::X {\n    fn parse(&self, deep: bool) {}\n}\n"}, {"src/a.rs": "pub trait Parse { fn parse(&self, deep: bool); }\n"}}},
		{"python another name, the old one beside it", files{"pkg/__init__.py": "", "pkg/first.py": rect, "user.py": "from pkg import first\n\n\ndef go(r):\n    return r.area(1)\n"},
			[]files{{"pkg/first.py": area}, {"pkg/first.py": area + "\n\n" + rect}, {"pkg/first.py": strings.ReplaceAll(area, "self, w", "self, w, h=1") + "\n\n" + rect}, {"pkg/first.py": rect}}},
		{"csharp class goes with a save of its user", files{"src/Box.cs": box, "src/user.cs": user},
			[]files{{"src/Box.cs": probeGone, "src/user.cs": user + "\n"}, {"src/Box.cs": box}, {"src/user.cs": user}}},
		{"csharp class goes alone", files{"src/Box.cs": box, "src/user.cs": user},
			[]files{{"src/Box.cs": probeGone}, {"src/Box.cs": box}}},
		{"csharp method gets another name", files{"one/One.cs": one, "two/Two.cs": two, "one/User.cs": useCs},
			[]files{{"one/One.cs": strings.ReplaceAll(one, "Turn", "Spin")}, {"one/One.cs": one}}},
		{"python module", files{"shop/__init__.py": "", "shop/area.py": py, "app/user.py": "from shop.area import Area, plain" + pyUse},
			[]files{{"shop/area.py": probeGone}, {"shop/area.py": py}}},
		{"python module of the package", files{"shop/__init__.py": "", "shop/area.py": py, "shop/user.py": "from . import area\n\n\ndef use():\n    area.plain()\n"},
			[]files{{"shop/area.py": probeGone}, {"shop/area.py": py}}},
		{"python relative", files{"shop/__init__.py": "", "shop/area.py": py, "shop/user.py": "from .area import Area, plain" + pyUse},
			[]files{{"shop/area.py": probeGone}, {"shop/area.py": py}}},
		{"python by name alone", files{"shop/area.py": py, "shop/user.py": "import area\n\n\ndef use():\n    area.plain()\n"},
			[]files{{"shop/area.py": probeGone}, {"shop/area.py": py}}},
		{"go field and method", files{"go.mod": "module example.test/shapes\n\ngo 1.24\n", "pkg/shapes/box.go": goBox, "pkg/shapes/ring.go": ring, "app/user.go": goApp},
			[]files{{"app/user.go": goApp + "\n// note\n"}, {"pkg/shapes/box.go": "package shapes\n"}, {"app/user.go": goApp}, {"pkg/shapes/moved.go": goBox}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree := maps.Clone(tc.files)
			mi, store, root := probeOpen(t, "saves", tree)
			base := "use"
			fmt.Printf("PROBE %s | start | %s\n", tc.name, probeRows(store, base))
			for i, step := range tc.steps {
				var paths []string
				for _, name := range slices.Sorted(maps.Keys(step)) {
					path := filepath.Join(root, filepath.FromSlash(name))
					paths = append(paths, path)
					if tree[name] = step[name]; step[name] == probeGone {
						delete(tree, name)
						require.NoError(t, os.Remove(path))
						continue
					}
					bumpMtime(t, path, step[name])
				}
				fmt.Printf("PROBE -- save %d begins\n", i+1)
				_, err := mi.IncrementalReindexRepo("app", paths)
				require.NoError(t, err)
				_, fresh, _ := probeOpen(t, fmt.Sprint("new", i), tree)
				saved, clean := probeRows(store, base), probeRows(fresh, base)
				word := "same"
				if saved != clean {
					word = "DIFFERENT"
				}
				fmt.Printf("PROBE %s | save %d %s\nPROBE   saved %s\nPROBE   new   %s\n", tc.name, i+1, word, saved, clean)
			}
		})
	}
}

// The same in a worktree, whose saves write layers.
func TestProbeWorktreeLinks(t *testing.T) {
	const (
		ring  = "package shapes\n\ntype Ring struct{}\n\nfunc (r Ring) Size() int { return 0 }\n"
		goBox = "package shapes\n\ntype Box struct{ Size int }\n\nfunc NewBox() *Box { return &Box{Size: 1} }\n"
		goApp = "package app\n\nimport \"example.test/shapes/pkg/shapes\"\n\nfunc Run(b *shapes.Box) int { return b.Size }\n"
	)
	const methods = "package shapes\n\nfunc (b *Box) Area() int { return b.Size }\n\nfunc (b *Box) Grow() { b.Size = 2 }\n"
	files := map[string]string{"go.mod": "module example.test/shapes\n\ngo 1.24\n", "pkg/shapes/box.go": goBox, "pkg/shapes/ring.go": ring, "app/user.go": goApp,
		"pkg/shapes/methods.go": methods, "pkg/shapes/use.go": "package shapes\n\nfunc Use(b *Box) int { return b.Size }\n"}
	for name, steps := range map[string][]map[string]string{
		"only the user":     {{"app/user.go": goApp + "\n// note\n"}, {"app/user.go": goApp + "\n// more\n"}},
		"the type is away":  {{"pkg/shapes/box.go": "package shapes\n\n// nothing\n"}, {"pkg/shapes/methods.go": methods + "\n// note\n", "app/user.go": goApp + "\n// note\n"}, {"pkg/shapes/moved.go": goBox}},
		"old file first":    {{"pkg/shapes/box.go": "package shapes\n\n// nothing\n"}, {"pkg/shapes/moved.go": goBox}},
		"user, then a body": {{"app/user.go": goApp + "\n// note\n"}, {"pkg/shapes/ring.go": ring + "\n// note\n"}},
	} {
		t.Run(name, func(t *testing.T) {
			f, _, l := mcpChainFixture(t, files, false)
			for i, step := range steps {
				fmt.Printf("PROBE -- save %d begins\n", i+1)
				mcpEdit(t, l, f, func() {
					for path, body := range step {
						builderWriteFile(t, f.worktree, path, body)
					}
				})
				view := chainMaterialize(t, f)
				saved := probeRows(view.Reader, "use")
				view.Close()
				clean := probeRows(kindParityClean(t, fmt.Sprint("probe", i), f.worktree, builderIndex), "use")
				word := "same"
				if saved != clean {
					word = "DIFFERENT"
				}
				fmt.Printf("PROBE worktree, %s | save %d %s\nPROBE   saved %s\nPROBE   new   %s\n", name, i+1, word, saved, clean)
			}
		})
	}
}
GO
gofmt -l internal/indexer/probe_links_shared_test.go
log=$(mktemp)
go test -v -trimpath -count=1 -timeout 30m -run '^(TestProbeWorktreeLinks|TestProbeLinks)$/^(the_type_is_away|go_field_and_method)$' ./internal/indexer/ > "$log" 2>&1; code=$?
grep -E '^PROBE|^\s*--- FAIL|trace_values|^(FAIL|ok|panic)|probe_links|Error:' "$log" | cut -c1-2500
[ "$(grep -c '^PROBE' "$log")" -gt 0 ] || tail -n 60 "$log"
echo "RESULT probe on $name exit $code"
[ "$(grep -c '^PROBE' "$log")" -gt 0 ]
