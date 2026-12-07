package goanalysis

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/platform"
	"github.com/zzet/gortex/internal/semantic"
)

// A path-independent dependency export still names the declaration in this
// checkout. The handle's call must keep the same target on the layer below;
// treating the imported position as outside the repository loses that edge.
func TestTypecheckCacheTrimmedExportsKeepContextDeclarations(t *testing.T) {
	root, g, reader := declarationFixture(t)
	p := newTestProvider(t)
	p.packagesLoad = func(cfg *packages.Config, patterns ...string) ([]*packages.Package, error) {
		trimmed := *cfg
		trimmed.BuildFlags = append(slices.Clone(cfg.BuildFlags), "-trimpath")
		return packages.Load(&trimmed, patterns...)
	}
	scope := cachedScope
	scope.Declarations = reader
	result, err := runCheckoutScope(t, p, g, root, scope)
	require.NoError(t, err)
	require.NotNil(t, result.Compiler)
	require.NotNil(t, result.Compiler.Cache)
	require.Empty(t, result.Compiler.Cache.Bypass)
	require.Equal(t, 1, result.Compiler.Cache.ClosureMisses)
	require.Contains(t, strings.Join(scopeOutput(t, g, p), "\n"),
		"edge api/api.go::Measure -calls-> impl/impl.go::Double",
		"trimmed dependency positions must map onto this checkout's unchanged declarations")
	reader.mu.Lock()
	asked := slices.Clone(reader.asked)
	reader.mu.Unlock()
	require.Contains(t, asked, "impl/impl.go")
	require.NotContains(t, asked, "other/other.go", "unprojected sibling uses must stay excluded")
}

func TestTypecheckCacheTrimmedExportsKeepLocalReplacementDeclarations(t *testing.T) {
	for _, inside := range []bool{true, false} {
		name := "outside"
		if inside {
			name = "inside"
		}
		t.Run(name, func(t *testing.T) {
			root, g, reader := declarationFixture(t)
			replacement := resolvedTempDir(t)
			if inside {
				replacement = filepath.Join(root, "localextra")
			}
			writeGoMod(t, replacement, "example.com/scope/extra")
			writeFile(t, replacement, "impl.go", readFixture(t, root, "impl/impl.go"))
			writeFile(t, root, "go.mod", readFixture(t, root, "go.mod")+
				"\nrequire example.com/scope/extra v0.0.0\nreplace example.com/scope/extra => "+filepath.ToSlash(replacement)+"\n")
			writeFile(t, root, "api/api.go", strings.Replace(readFixture(t, root, "api/api.go"),
				`"example.com/scope/impl"`, `"example.com/scope/extra"`, 1))
			// The layer below has a same-name declaration. Only a replacement
			// whose listed source is actually inside this checkout may use it.
			nodes := reader.nodes["impl/impl.go"]
			delete(reader.nodes, "impl/impl.go")
			for _, node := range nodes {
				node.ID = strings.Replace(node.ID, "impl/impl.go", "localextra/impl.go", 1)
				node.FilePath = "localextra/impl.go"
			}
			reader.nodes["localextra/impl.go"] = nodes
			p := newTestProvider(t)
			p.packagesLoad = func(cfg *packages.Config, patterns ...string) ([]*packages.Package, error) {
				trimmed := *cfg
				trimmed.BuildFlags = append(slices.Clone(cfg.BuildFlags), "-trimpath")
				return packages.Load(&trimmed, patterns...)
			}
			scope := cachedScope
			scope.Declarations = reader
			result, err := runCheckoutScope(t, p, g, root, scope)
			require.NoError(t, err)
			require.NotNil(t, result.Compiler.Cache)
			require.Empty(t, result.Compiler.Cache.Bypass)
			joined := strings.Join(scopeOutput(t, g, p), "\n")
			want := "edge api/api.go::Measure -calls-> localextra/impl.go::Double"
			if inside {
				require.Contains(t, joined, want, "local replacements keep their current checkout declarations")
				require.Contains(t, reader.asked, "localextra/impl.go")
			} else {
				require.NotContains(t, joined, want, "an outside replacement must not bind to a checkout's decoy declaration")
				require.NotContains(t, reader.asked, "localextra/impl.go")
			}
		})
	}
}

func TestCheckoutTrimmedDeclarationFilesRequireListedCheckoutIdentity(t *testing.T) {
	root := resolvedTempDir(t)
	inside := filepath.Join(root, "impl")
	outside := resolvedTempDir(t)
	owned := &packages.Package{PkgPath: "example.com/scope/impl", Dir: inside,
		GoFiles:         []string{filepath.Join(inside, "impl.go")},
		CompiledGoFiles: []string{filepath.Join(inside, "_cgo_gotypes.go")}}
	foreign := &packages.Package{PkgPath: "example.com/scope/other", Dir: outside,
		GoFiles: []string{filepath.Join(outside, "impl.go")}}
	pkg := &packages.Package{Imports: map[string]*packages.Package{"owned": owned, "foreign": foreign}}
	aliases := checkoutTrimmedDeclarationFiles([]*packages.Package{pkg}, root, "example.com/scope")
	require.Equal(t, map[string]string{"example.com/scope/impl/impl.go": "impl/impl.go"}, aliases,
		"only exact listed Go files acquire an alias; generated, unknown and outside paths remain unavailable")
}

// Identical checkout content should share dependency export artifacts even
// when its absolute directory differs. A source change must still produce a
// different artifact; no retained state or metadata is transferred between
// these independent checkout loads.
func TestTypecheckCacheExportsReuseAcrossCheckouts(t *testing.T) {
	first, second := scopeFixture(t), scopeFixture(t)
	p := newTestProvider(t)
	export := func(root string) string {
		t.Helper()
		listing, err := p.runListing(t.Context(), root, []string{"./api"}, nil)
		require.NoError(t, err)
		for _, pkg := range listing.pkgs {
			if pkg.PkgPath == "example.com/scope/helper" {
				require.Equal(t, filepath.Join(root, "helper"), pkg.Dir,
					"package metadata must stay bound to the checkout being loaded")
				require.NotEmpty(t, pkg.ExportFile)
				return pkg.ExportFile
			}
		}
		t.Fatal("helper dependency absent from listing")
		return ""
	}
	firstExport := export(first)
	require.Equal(t, firstExport, export(second), "unchanged dependencies share a path-independent Go cache artifact")
	writeFile(t, second, "helper/helper.go", strings.Replace(readFixture(t, second, "helper/helper.go"),
		"w.N = n", "w.N = n + 1", 1))
	require.NotEqual(t, firstExport, export(second), "changed dependency content cannot reuse the old artifact")
	require.Equal(t, firstExport, export(first), "another checkout's edit cannot replace this checkout's dependency")
}

func buildCompileCounterToolexec(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/compilecounter\n\ngo 1.21\n"), 0o600))
	src := `package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func main() {
	if len(os.Args) < 2 {
		os.Exit(2)
	}
	tool := os.Args[1]
	args := os.Args[2:]
	base := strings.ToLower(filepath.Base(tool))
	isVersion := false
	for _, a := range args {
		if strings.HasPrefix(a, "-V=") {
			isVersion = true
			break
		}
	}
	if strings.HasPrefix(base, "compile") && !isVersion {
		if logPath := os.Getenv("GORTEX_TEST_COMPILE_LOG"); logPath != "" {
			if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
				_, _ = fmt.Fprintf(f, "%s %s\n", base, strings.Join(args, " "))
				_ = f.Close()
			}
		}
	}
	cmd := exec.Command(tool, args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			os.Exit(exitErr.ExitCode())
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte(src), 0o600))
	exeName := "compilecounter"
	if runtime.GOOS == "windows" {
		exeName += ".exe"
	}
	exePath := filepath.Join(dir, exeName)
	cmd := exec.Command("go", "build", "-trimpath", "-buildvcs=false", "-o", exePath, ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOWORK=off")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "build compilecounter failed:\n%s", string(out))
	return exePath
}

func makeReplacedCheckout(t *testing.T) string {
	t.Helper()
	root := resolvedTempDir(t)
	writeFile(t, root, "go.mod", `module example.com/repcheckout

go 1.21

require example.com/repdep v0.0.0

replace example.com/repdep => ./thirdparty/repdep
`)
	writeFile(t, root, "thirdparty/repdep/go.mod", "module example.com/repdep\n\ngo 1.21\n")
	writeFile(t, root, "thirdparty/repdep/repdep.go", `package repdep

// Add adds one.
func Add(n int) int { return n + 1 }
`)
	writeFile(t, root, "impl/impl.go", `package impl

import "example.com/repdep"

// Double doubles after repdep.Add.
func Double(n int) int { return repdep.Add(n) * 2 }
`)
	writeFile(t, root, "api/api.go", `package api

import "example.com/repcheckout/impl"

// Measure calls impl.Double.
func Measure() int { return impl.Double(3) }
`)
	return root
}

func TestLoadCompilerProgramSharesTrimpathExportsWithListingAcrossCheckouts(t *testing.T) {
	t.Setenv("GORTEX_GOTYPES_NEEDDEPS", "")
	first := makeReplacedCheckout(t)
	second := makeReplacedCheckout(t)

	counterExe := buildCompileCounterToolexec(t)
	quotedCounter := platform.QuoteGoToolexecArg(counterExe)
	require.NotEmpty(t, quotedCounter)

	readLogLines := func(path string) []string {
		data, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			return nil
		}
		require.NoError(t, err)
		trimmed := strings.TrimSpace(string(data))
		if trimmed == "" {
			return nil
		}
		return strings.Split(trimmed, "\n")
	}

	t.Run("listing_then_loadCompilerProgram", func(t *testing.T) {
		t.Setenv("GOCACHE", t.TempDir())
		logPath := filepath.Join(t.TempDir(), "compile.log")
		t.Setenv("GORTEX_TEST_COMPILE_LOG", logPath)

		p := newTestProvider(t)
		_, err := p.runListing(context.Background(), first, []string{"./api"}, nil)
		require.NoError(t, err)

		var mu sync.Mutex
		var recordedFlags []string
		p.packagesLoad = func(cfg *packages.Config, patterns ...string) ([]*packages.Package, error) {
			mu.Lock()
			recordedFlags = slices.Clone(cfg.BuildFlags)
			mu.Unlock()
			cloned := *cfg
			cloned.BuildFlags = append(slices.Clone(cfg.BuildFlags), "-toolexec="+quotedCounter)
			return packages.Load(&cloned, patterns...)
		}

		prog, err := p.loadCompilerProgram(context.Background(), second, nil, "./api")
		require.NoError(t, err)
		require.NotEmpty(t, prog.pkgs)

		mu.Lock()
		flags := slices.Clone(recordedFlags)
		mu.Unlock()
		require.Contains(t, flags, "-trimpath")
		require.Contains(t, flags, "-buildvcs=false")
		require.Empty(t, readLogLines(logPath),
			"loadCompilerProgram in second checkout should reuse runListing's -trimpath GOCACHE with zero compile invocations")
	})

	t.Run("loadCompilerProgram_then_listing", func(t *testing.T) {
		t.Setenv("GOCACHE", t.TempDir())
		logPath := filepath.Join(t.TempDir(), "compile.log")
		t.Setenv("GORTEX_TEST_COMPILE_LOG", logPath)

		p := newTestProvider(t)
		p.packagesLoad = nil
		prog, err := p.loadCompilerProgram(context.Background(), first, nil, "./api")
		require.NoError(t, err)
		require.NotEmpty(t, prog.pkgs)

		listing, err := p.runListing(context.Background(), second, []string{"./api"}, []string{"-toolexec=" + quotedCounter})
		require.NoError(t, err)
		require.NotEmpty(t, listing.pkgs)
		for _, pkg := range listing.pkgs {
			if pkg.PkgPath == "example.com/repcheckout/impl" || pkg.PkgPath == "example.com/repdep" {
				require.NotEmpty(t, pkg.ExportFile, "%s must have ExportFile", pkg.PkgPath)
			}
		}
		require.Empty(t, readLogLines(logPath),
			"runListing in second checkout should reuse loadCompilerProgram's -trimpath GOCACHE with zero compile invocations")
	})

	t.Run("uncached_checkout_declaration_parity", func(t *testing.T) {
		root, g, reader := declarationFixture(t)
		pUncached := newTestProvider(t)
		uncachedScope := semantic.CheckoutCompilerScope{HandleRoots: true, TypecheckCache: false, Declarations: reader}
		_, err := runCheckoutScope(t, pUncached, g, root, uncachedScope)
		require.NoError(t, err)
		uncachedOut := strings.Join(scopeOutput(t, g, pUncached), "\n")
		require.Contains(t, uncachedOut, "edge api/api.go::Measure -calls-> impl/impl.go::Double")

		root2, g2, reader2 := declarationFixture(t)
		pCached := newTestProvider(t)
		scopeCached := cachedScope
		scopeCached.Declarations = reader2
		_, err = runCheckoutScope(t, pCached, g2, root2, scopeCached)
		require.NoError(t, err)
		cachedOut := strings.Join(scopeOutput(t, g2, pCached), "\n")
		require.Contains(t, cachedOut, "edge api/api.go::Measure -calls-> impl/impl.go::Double")
		require.Equal(t, cachedOut, uncachedOut)
	})
}

func TestTypecheckCacheClosureMapsNewlyImportedTrimmedDeclaration(t *testing.T) {
	root := resolvedTempDir(t)
	writeGoMod(t, root, "example.com/closuremap")
	writeFile(t, root, "leaf/leaf.go", `package leaf

// Item is declared in leaf.
type Item struct{}

// Run executes an item.
func (Item) Run() int { return 7 }
`)
	writeFile(t, root, "mid/mid.go", `package mid

// Value is mid's initial API before importing leaf.
func Value() int { return 1 }
`)
	writeFile(t, root, "app/app.go", `package app

import "example.com/closuremap/mid"

// Call invokes mid.
func Call() int { return mid.Value() }
`)

	p := newTestProvider(t)
	// First pass warms st.meta with app, mid, and leaf while mid does NOT yet import leaf.
	warmHandle := graph.New()
	warmHandle.AddNode(&graph.Node{ID: "app/app.go", Kind: graph.KindFile, Name: "app.go", FilePath: "app/app.go", StartLine: 1, EndLine: 6, Language: "go"})
	warmHandle.AddNode(&graph.Node{ID: "app/app.go::Call", Kind: graph.KindFunction, Name: "Call", FilePath: "app/app.go", StartLine: 6, EndLine: 6, Language: "go"})
	warmHandle.AddNode(&graph.Node{ID: "leaf/leaf.go", Kind: graph.KindFile, Name: "leaf.go", FilePath: "leaf/leaf.go", StartLine: 1, EndLine: 7, Language: "go"})
	warmHandle.AddNode(&graph.Node{ID: "leaf/leaf.go::Item", Kind: graph.KindType, Name: "Item", FilePath: "leaf/leaf.go", StartLine: 4, EndLine: 4, Language: "go"})
	warmHandle.AddNode(&graph.Node{ID: "leaf/leaf.go::Item.Run", Kind: graph.KindMethod, Name: "Run", FilePath: "leaf/leaf.go", StartLine: 7, EndLine: 7, Language: "go"})
	_, err := runCheckoutScope(t, p, warmHandle, root, cachedScope)
	require.NoError(t, err)

	// Edit mid on disk to import leaf and return leaf.Item without relisting.
	writeFile(t, root, "mid/mid.go", `package mid

import "example.com/closuremap/leaf"

// Get returns a leaf.Item.
func Get() leaf.Item { return leaf.Item{} }
`)
	writeFile(t, root, "app/app.go", `package app

import "example.com/closuremap/mid"

// Call invokes leaf.Item.Run through mid.Get.
func Call() int { return (mid.Get()).Run() }
`)

	appHandle := graph.New()
	appHandle.AddNode(&graph.Node{ID: "app/app.go", Kind: graph.KindFile, Name: "app.go", FilePath: "app/app.go", StartLine: 1, EndLine: 6, Language: "go"})
	appHandle.AddNode(&graph.Node{ID: "app/app.go::Call", Kind: graph.KindFunction, Name: "Call", FilePath: "app/app.go", StartLine: 6, EndLine: 6, Language: "go"})
	reader := &recordingDeclarationReader{nodes: map[string][]*graph.Node{
		"mid/mid.go": {
			{ID: "mid/mid.go", Kind: graph.KindFile, Name: "mid.go", FilePath: "mid/mid.go", StartLine: 1, EndLine: 6, Language: "go"},
			{ID: "mid/mid.go::Get", Kind: graph.KindFunction, Name: "Get", FilePath: "mid/mid.go", StartLine: 6, EndLine: 6, Language: "go"},
		},
		"leaf/leaf.go": {
			{ID: "leaf/leaf.go", Kind: graph.KindFile, Name: "leaf.go", FilePath: "leaf/leaf.go", StartLine: 1, EndLine: 7, Language: "go"},
			{ID: "leaf/leaf.go::Item", Kind: graph.KindType, Name: "Item", FilePath: "leaf/leaf.go", StartLine: 4, EndLine: 4, Language: "go"},
			{ID: "leaf/leaf.go::Item.Run", Kind: graph.KindMethod, Name: "Run", FilePath: "leaf/leaf.go", StartLine: 7, EndLine: 7, Language: "go"},
		},
	}}

	scope := cachedScope
	scope.Declarations = reader
	res, err := runCheckoutScope(t, p, appHandle, root, scope)
	require.NoError(t, err)
	require.NotNil(t, res.Compiler)
	require.NotNil(t, res.Compiler.Cache)
	require.Empty(t, res.Compiler.Cache.Bypass)
	require.Equal(t, 0, res.Compiler.Cache.ClosureMisses)
	require.Equal(t, 1, res.Compiler.Cache.SourceDependencies)

	out := strings.Join(scopeOutput(t, appHandle, p), "\n")
	require.Contains(t, out, "edge app/app.go::Call -calls-> leaf/leaf.go::Item.Run",
		"closure traversal must resolve trimmed declarations of packages newly imported by a sourceDependency")
}

func TestCgoTrimpathPositionsRemapAcrossCheckouts(t *testing.T) {
	if os.Getenv("CGO_ENABLED") == "0" {
		t.Skip("cgo disabled")
	}
	t.Setenv("GOCACHE", t.TempDir())

	writeCgoRepo := func(root string) {
		writeGoMod(t, root, "example.com/cgoremap")
		writeFile(t, root, "leaf/leaf.go", `package leaf

// Handle is returned by cgo_pkg.Alloc.
type Handle struct {
	N int
}

// NewHandle constructs a Handle.
func NewHandle() Handle {
	return Handle{N: 1}
}
`)
		writeFile(t, root, "cgo_pkg/wrap.go", `package cgo_pkg

// #include <stdlib.h>
import "C"

import "example.com/cgoremap/leaf"

// Alloc allocates a Handle via leaf and C.
func Alloc() leaf.Handle {
	h := leaf.NewHandle()
	h.N += int(C.abs(-1))
	return h
}
`)
		writeFile(t, root, "app/app.go", `package app

import "example.com/cgoremap/cgo_pkg"

// Use calls cgo_pkg.Alloc.
func Use() int {
	return cgo_pkg.Alloc().N
}
`)
	}

	buildFullGraph := func() *graph.Graph {
		g := graph.New()
		add := func(id string, kind graph.NodeKind, name, file string, start, end int) {
			g.AddNode(&graph.Node{ID: id, Kind: kind, Name: name, FilePath: file, StartLine: start, EndLine: end, Language: "go"})
		}
		add("leaf/leaf.go", graph.KindFile, "leaf.go", "leaf/leaf.go", 1, 11)
		add("leaf/leaf.go::Handle", graph.KindType, "Handle", "leaf/leaf.go", 4, 6)
		add("leaf/leaf.go::NewHandle", graph.KindFunction, "NewHandle", "leaf/leaf.go", 9, 11)
		add("cgo_pkg/wrap.go", graph.KindFile, "wrap.go", "cgo_pkg/wrap.go", 1, 13)
		add("cgo_pkg/wrap.go::Alloc", graph.KindFunction, "Alloc", "cgo_pkg/wrap.go", 9, 13)
		add("app/app.go", graph.KindFile, "app.go", "app/app.go", 1, 8)
		add("app/app.go::Use", graph.KindFunction, "Use", "app/app.go", 6, 8)
		return g
	}

	leafDeclNodes := []*graph.Node{
		{ID: "leaf/leaf.go", Kind: graph.KindFile, Name: "leaf.go", FilePath: "leaf/leaf.go", StartLine: 1, EndLine: 11, Language: "go"},
		{ID: "leaf/leaf.go::Handle", Kind: graph.KindType, Name: "Handle", FilePath: "leaf/leaf.go", StartLine: 4, EndLine: 6, Language: "go"},
		{ID: "leaf/leaf.go::NewHandle", Kind: graph.KindFunction, Name: "NewHandle", FilePath: "leaf/leaf.go", StartLine: 9, EndLine: 11, Language: "go"},
	}
	cgoDeclNodes := []*graph.Node{
		{ID: "cgo_pkg/wrap.go", Kind: graph.KindFile, Name: "wrap.go", FilePath: "cgo_pkg/wrap.go", StartLine: 1, EndLine: 13, Language: "go"},
		{ID: "cgo_pkg/wrap.go::Alloc", Kind: graph.KindFunction, Name: "Alloc", FilePath: "cgo_pkg/wrap.go", StartLine: 9, EndLine: 13, Language: "go"},
	}

	wt1 := resolvedTempDir(t)
	wt2 := resolvedTempDir(t)
	writeCgoRepo(wt1)
	writeCgoRepo(wt2)

	// 0. Enrich wt1 first so GOCACHE holds wrap.cgo1.go with //line <wt1>/cgo_pkg/wrap.go:1:1,
	// then delete wt1 completely from disk before exercising wt2.
	p1 := newTestProvider(t)
	g1 := buildFullGraph()
	_, err := p1.EnrichRepo(g1, "", wt1)
	require.NoError(t, err)
	require.NoError(t, os.RemoveAll(wt1))

	// 1. Whole-module EnrichRepo in wt2 (loadCompilerProgram).
	t.Run("whole_module_enrich_repo", func(t *testing.T) {
		p2 := newTestProvider(t)
		g2 := buildFullGraph()
		_, err := p2.EnrichRepo(g2, "", wt2)
		require.NoError(t, err)

		out := strings.Join(scopeOutput(t, g2, p2), "\n")
		require.Contains(t, out, "edge app/app.go::Use -calls-> cgo_pkg/wrap.go::Alloc")
		require.Contains(t, out, "edge cgo_pkg/wrap.go::Alloc -calls-> leaf/leaf.go::NewHandle")
		require.Contains(t, out, "binding cgo_pkg/wrap.go:10:h=Handle")

		allocNode := g2.GetNode("cgo_pkg/wrap.go::Alloc")
		require.NotNil(t, allocNode)
		require.NotEmpty(t, allocNode.Meta["semantic_type"], "Alloc must receive semantic_type stamp")
		require.NotEmpty(t, allocNode.Meta["return_type"], "Alloc must receive return_type stamp")

		// Also verify direct buildGoNodeStamps wrapper delegation remaps CGO positions.
		prog, err := p2.loadCompilerProgram(context.Background(), wt2, nil, "./cgo_pkg")
		require.NoError(t, err)
		stamps, err := buildGoNodeStamps(context.Background(), prog.pkgs, prog.fset, wt2, "", map[string][]*graph.Node{
			"cgo_pkg/wrap.go": cgoDeclNodes,
		})
		require.NoError(t, err)
		require.NotEmpty(t, stamps["cgo_pkg/wrap.go::Alloc"].semanticType)
		require.NotEmpty(t, stamps["cgo_pkg/wrap.go::Alloc"].returnType)
	})

	// 2. Handle-rooted cached runCheckoutScope over cgo_pkg with leaf on Declarations.
	t.Run("handle_rooted_cgo_root", func(t *testing.T) {
		p2 := newTestProvider(t)
		g2 := graph.New()
		g2.AddNode(&graph.Node{ID: "cgo_pkg/wrap.go", Kind: graph.KindFile, Name: "wrap.go", FilePath: "cgo_pkg/wrap.go", StartLine: 1, EndLine: 13, Language: "go"})
		g2.AddNode(&graph.Node{ID: "cgo_pkg/wrap.go::Alloc", Kind: graph.KindFunction, Name: "Alloc", FilePath: "cgo_pkg/wrap.go", StartLine: 9, EndLine: 13, Language: "go"})
		reader := &recordingDeclarationReader{nodes: map[string][]*graph.Node{"leaf/leaf.go": leafDeclNodes}}
		scope := cachedScope
		scope.Declarations = reader
		res, err := runCheckoutScope(t, p2, g2, wt2, scope)
		require.NoError(t, err)
		require.Greater(t, res.SymbolsCovered, 0)

		out := strings.Join(scopeOutput(t, g2, p2), "\n")
		require.Contains(t, out, "edge cgo_pkg/wrap.go::Alloc -calls-> leaf/leaf.go::NewHandle")
		require.Contains(t, out, "binding cgo_pkg/wrap.go:10:h=Handle")

		allocNode := g2.GetNode("cgo_pkg/wrap.go::Alloc")
		require.NotNil(t, allocNode)
		require.NotEmpty(t, allocNode.Meta["semantic_type"])
		require.NotEmpty(t, allocNode.Meta["return_type"])
	})

	// 3. Handle-rooted runCheckoutScope over app with cgo_pkg served via Declarations (both uncached and cached).
	for _, tc := range []struct {
		name  string
		cache bool
	}{
		{name: "app_declarations_uncached", cache: false},
		{name: "app_declarations_cached", cache: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p2 := newTestProvider(t)
			g2 := graph.New()
			g2.AddNode(&graph.Node{ID: "app/app.go", Kind: graph.KindFile, Name: "app.go", FilePath: "app/app.go", StartLine: 1, EndLine: 8, Language: "go"})
			g2.AddNode(&graph.Node{ID: "app/app.go::Use", Kind: graph.KindFunction, Name: "Use", FilePath: "app/app.go", StartLine: 6, EndLine: 8, Language: "go"})
			reader := &recordingDeclarationReader{nodes: map[string][]*graph.Node{"cgo_pkg/wrap.go": cgoDeclNodes}}
			scope := semantic.CheckoutCompilerScope{HandleRoots: true, TypecheckCache: tc.cache, Declarations: reader}
			_, err := runCheckoutScope(t, p2, g2, wt2, scope)
			require.NoError(t, err)
			out := strings.Join(scopeOutput(t, g2, p2), "\n")
			require.Contains(t, out, "edge app/app.go::Use -calls-> cgo_pkg/wrap.go::Alloc")
		})
	}

	// 4. EnrichFiles on cgo_pkg/wrap.go.
	t.Run("enrich_files_cgo", func(t *testing.T) {
		p2 := newTestProvider(t)
		g2 := buildFullGraph()
		_, err := p2.EnrichFiles(g2, "", wt2, []string{"cgo_pkg/wrap.go"})
		require.NoError(t, err)
		typ, ok := p2.LookupTypeAtLine("cgo_pkg/wrap.go", 10)
		require.True(t, ok, "EnrichFiles must record local binding h on cgo_pkg/wrap.go:10")
		require.Equal(t, "Handle", typ)
	})

	// 5. Cached sourceDependencies CGO case: warm wt2 against wt1's GOCACHE,
	// edit leaf/leaf.go in wt2 so cgo_pkg is checked as a sourceDependency over
	// wt1's cached wrap.cgo1.go while app is on the handle and cgo_pkg is on Declarations.
	t.Run("cached_source_dependencies_cgo", func(t *testing.T) {
		p2 := newTestProvider(t)
		appHandle := func() *graph.Graph {
			g := graph.New()
			g.AddNode(&graph.Node{ID: "app/app.go", Kind: graph.KindFile, Name: "app.go", FilePath: "app/app.go", StartLine: 1, EndLine: 8, Language: "go"})
			g.AddNode(&graph.Node{ID: "app/app.go::Use", Kind: graph.KindFunction, Name: "Use", FilePath: "app/app.go", StartLine: 6, EndLine: 8, Language: "go"})
			return g
		}
		reader := &recordingDeclarationReader{nodes: map[string][]*graph.Node{"cgo_pkg/wrap.go": cgoDeclNodes}}
		scope := cachedScope
		scope.Declarations = reader

		// Warm wt2's st.meta against wt1's GOCACHE.
		_, err := runCheckoutScope(t, p2, appHandle(), wt2, scope)
		require.NoError(t, err)

		// Edit leaf/leaf.go in wt2 so cgo_pkg becomes a sourceDependency over wt1's cached wrap.cgo1.go.
		writeFile(t, wt2, "leaf/leaf.go", `package leaf

// Handle is returned by cgo_pkg.Alloc.
type Handle struct {
	N int
}

// NewHandle constructs a Handle (edited).
func NewHandle() Handle {
	return Handle{N: 2}
}
`)
		g2 := appHandle()
		res, err := runCheckoutScope(t, p2, g2, wt2, scope)
		require.NoError(t, err)
		require.NotNil(t, res.Compiler)
		require.NotNil(t, res.Compiler.Cache)
		require.Empty(t, res.Compiler.Cache.Bypass)
		require.Equal(t, 0, res.Compiler.Cache.ClosureMisses)
		require.GreaterOrEqual(t, res.Compiler.Cache.SourceDependencies, 1)

		out := strings.Join(scopeOutput(t, g2, p2), "\n")
		require.Contains(t, out, "edge app/app.go::Use -calls-> cgo_pkg/wrap.go::Alloc",
			"sourceDependency CGO check over wt1's cached wrap.cgo1.go must preserve app -> cgo_pkg edge")
	})
}
