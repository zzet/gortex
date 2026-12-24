package goanalysis

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"

	"github.com/zzet/gortex/internal/semantic"
)

func countingPassListings(p *Provider) func() int {
	var (
		mu    sync.Mutex
		lists int
	)
	p.packagesLoad = func(cfg *packages.Config, patterns ...string) ([]*packages.Package, error) {
		if cfg.Mode&packages.NeedExportFile != 0 && !warmupListingFlags(cfg) {
			mu.Lock()
			lists++
			mu.Unlock()
		}
		return packages.Load(cfg, patterns...)
	}
	return func() int {
		mu.Lock()
		defer mu.Unlock()
		return lists
	}
}

func TestDemandClosureListingServesTheNextPass(t *testing.T) {
	root := typecheckCacheFixture(t)
	p := newTestProvider(t)
	t.Cleanup(func() { _ = p.Close() })
	lists := countingPassListings(p)
	files := []string{filepath.Join(root, "helper", "helper.go"), filepath.Join(root, "README.md")}

	require.Equal(t, demandClosureListed, p.PrepareCheckoutClosure(t.Context(), root, files, cachedScope))
	require.Equal(t, 1, lists())
	require.Equal(t, demandClosureWarm, p.PrepareCheckoutClosure(t.Context(), root, files, cachedScope),
		"a listed root is not listed again")
	require.Equal(t, 1, lists())

	c := retentionPass(t, p, root, helperHandle, true, "pass after the demand listing")
	require.Empty(t, c.Bypass)
	require.Equal(t, 1, c.ClosureHits, "miss %q (%s)", c.MissReason, c.MissPackage)
	require.Equal(t, 0, c.ClosureMisses)
	require.Equal(t, 1, lists(), "the pass lists nothing itself")
}

func TestDemandClosureListingNeverServesALaterImport(t *testing.T) {
	root := typecheckCacheFixture(t)
	p := newTestProvider(t)
	t.Cleanup(func() { _ = p.Close() })
	lists := countingPassListings(p)
	require.Equal(t, demandClosureListed, p.PrepareCheckoutClosure(t.Context(), root, []string{filepath.Join(root, "helper", "helper.go")}, cachedScope))

	// The write that lands after the listing adds an import the listed
	// closure does not hold.
	writeFile(t, root, "helper/helper.go", `package helper

import "strconv"

// Wrapped is a named type the handle's package binds.
type Wrapped struct {
	N int
	S string
}

// Wrap is outside the handle.
func Wrap(n int) Wrapped {
	var w Wrapped
	w.N = n
	w.S = strconv.Itoa(n)
	return w
}
`)
	g := retentionHandle("helper/helper.go", "Wrap", 12, 17)()
	result, err := runCheckoutScope(t, p, g, root, cachedScope)
	require.NoError(t, err)
	clean := newTestProvider(t)
	t.Cleanup(func() { _ = clean.Close() })
	full := retentionHandle("helper/helper.go", "Wrap", 12, 17)()
	_, err = runCheckoutScope(t, clean, full, root, semantic.CheckoutCompilerScope{})
	require.NoError(t, err)
	require.Equal(t, scopeOutput(t, full, clean), scopeOutput(t, g, p))
	require.Contains(t, strings.Join(scopeOutput(t, g, p), "\n"), "edge helper/helper.go::Wrap -calls-> ext::go:strconv::Itoa")
	c := result.Compiler.Cache
	require.Equal(t, 1, c.ClosureMisses)
	require.Equal(t, "import_added", c.MissReason)
	require.Equal(t, 2, lists(), "the pass lists the changed root itself")
}

func TestDemandClosureListingLeavesAHeldStateAlone(t *testing.T) {
	root := typecheckCacheFixture(t)
	p := newTestProvider(t)
	t.Cleanup(func() { _ = p.Close() })
	lists := countingPassListings(p)
	loadDir, reason := p.warmupEligible(root)
	require.Empty(t, reason)
	st := p.typecheckState(loadDir, goManifestDigest(loadDir))
	st.mu.Lock()
	outcome := p.PrepareCheckoutClosure(t.Context(), root, []string{filepath.Join(root, "helper", "helper.go")}, cachedScope)
	st.mu.Unlock()
	require.Equal(t, demandClosureBusy, outcome)
	require.Equal(t, 0, lists())
}

// A write burst defers many builds. A listing that failed is not repeated at
// each of them, only when another package joins or after a pass.
func TestDemandClosureFailedListingWaitsForAnotherRoot(t *testing.T) {
	root := typecheckCacheFixture(t)
	p := newTestProvider(t)
	t.Cleanup(func() { _ = p.Close() })
	lists := 0
	p.packagesLoad = func(*packages.Config, ...string) ([]*packages.Package, error) {
		lists++
		return nil, errors.New("go list failed")
	}
	helper := filepath.Join(root, "helper", "helper.go")
	prepare := func(files ...string) string {
		return p.PrepareCheckoutClosure(t.Context(), root, files, cachedScope)
	}
	require.Equal(t, demandClosureFailed, prepare(helper))
	require.Equal(t, demandClosureGaveUp, prepare(helper))
	require.Equal(t, 1, lists)
	writeFile(t, root, "another/another.go", "package another\n\nfunc Another() {}\n")
	require.Equal(t, demandClosureFailed, prepare(helper, filepath.Join(root, "another", "another.go")))
	require.Equal(t, 2, lists, "a new root tries once more")

	p.packagesLoad = packages.Load
	require.Equal(t, demandClosureGaveUp, prepare(helper))
	retentionPass(t, p, root, helperHandle, true, "pass after the failed listing")
	require.Equal(t, demandClosureListed, prepare(filepath.Join(root, "another", "another.go")), "a pass starts over")
}

// Preparation runs ahead of the pass, so it must not decide that the retained
// cache is out of date: the manifest can still change back.
func TestDemandClosureKeepsACacheOfOtherManifests(t *testing.T) {
	root := typecheckCacheFixture(t)
	p := newTestProvider(t)
	t.Cleanup(func() { _ = p.Close() })
	retentionPass(t, p, root, helperHandle, true, "warm the cache")
	loadDir, reason := p.warmupEligible(root)
	require.Empty(t, reason)
	digest := goManifestDigest(loadDir)
	warm := p.typecheckState(loadDir, digest)
	mod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	require.NoError(t, err)
	writeFile(t, root, "go.mod", string(mod)+"\n// changed\n")
	lists := countingPassListings(p)
	require.Equal(t, demandClosureManifest, p.PrepareCheckoutClosure(t.Context(), root, []string{filepath.Join(root, "helper", "helper.go")}, cachedScope))
	require.Zero(t, lists())
	require.Same(t, warm, p.typecheckState(loadDir, digest))
}

func TestDemandClosureListingSwitchAndScope(t *testing.T) {
	root := typecheckCacheFixture(t)
	p := newTestProvider(t)
	t.Cleanup(func() { _ = p.Close() })
	lists := countingPassListings(p)
	files := []string{filepath.Join(root, "helper", "helper.go")}

	t.Setenv("GORTEX_GOTYPES_DEMAND_CLOSURE", "0")
	require.Equal(t, demandClosureDisabled, p.PrepareCheckoutClosure(t.Context(), root, files, cachedScope))
	t.Setenv("GORTEX_GOTYPES_DEMAND_CLOSURE", "")

	manifest := cachedScope
	manifest.ManifestChanged = true
	require.Equal(t, demandClosureDisabled, p.PrepareCheckoutClosure(t.Context(), root, files, manifest),
		"a manifest change makes the pass load the whole module")
	require.Equal(t, demandClosureNoGo, p.PrepareCheckoutClosure(t.Context(), root, []string{filepath.Join(root, "README.md")}, cachedScope))
	require.Equal(t, demandClosureNoGo, p.PrepareCheckoutClosure(t.Context(), root, []string{filepath.Join(filepath.Dir(root), "outside.go")}, cachedScope))
	require.Equal(t, 0, lists())
}

// change runs on either side of the real Go command, before loadListing
// samples the directory. All three fixtures still compile after the change.
func demandListingDuringEdit(t *testing.T, root string, before, after func()) {
	t.Helper()
	p := newTestProvider(t)
	t.Cleanup(func() { _ = p.Close() })
	listed := false
	p.packagesLoad = func(cfg *packages.Config, patterns ...string) ([]*packages.Package, error) {
		if before != nil {
			before()
		}
		pkgs, err := packages.Load(cfg, patterns...)
		require.NoError(t, err)
		require.NotEmpty(t, pkgs)
		listed = true
		after()
		return pkgs, nil
	}
	p.PrepareCheckoutClosure(t.Context(), root, []string{filepath.Join(root, "p", "use.go")}, cachedScope)
	require.True(t, listed, "the edit must overlap the listing")
	p.packagesLoad = packages.Load
	handle := retentionHandle("p/use.go", "Use", 3, 6)
	clean := newTestProvider(t)
	t.Cleanup(func() { _ = clean.Close() })
	full := handle()
	_, err := runCheckoutScope(t, clean, full, root, semantic.CheckoutCompilerScope{})
	require.NoError(t, err)
	want := scopeOutput(t, full, clean)
	require.Contains(t, want, "binding p/use.go:4:x=Right")
	actual := handle()
	_, err = runCheckoutScope(t, p, actual, root, cachedScope)
	require.NoError(t, err)
	require.Equal(t, want, scopeOutput(t, actual, p))
}

func TestDemandClosureBuildConstraintSwap(t *testing.T) {
	root := resolvedTempDir(t)
	writeGoMod(t, root, "example.com/closure")
	writeFile(t, root, "p/use.go", "package p\n\nfunc Use() int {\n x := Pick()\n return x.N\n}\n")
	tags := func(a, b string) {
		writeFile(t, root, "p/a.go", "//go:build "+a+"\n\npackage p\ntype Left struct{N int}\nfunc Pick() Left {return Left{1}}\n")
		writeFile(t, root, "p/b.go", "//go:build "+b+"\n\npackage p\ntype Right struct{N int}\nfunc Pick() Right {return Right{2}}\n")
	}
	tags("!gortex_disabled", "gortex_disabled")
	demandListingDuringEdit(t, root, nil, func() { tags("gortex_disabled", "!gortex_disabled") })
}

func TestDemandClosureRemovedDependencyOverride(t *testing.T) {
	root := resolvedTempDir(t)
	writeGoMod(t, root, "example.com/closure")
	writeFile(t, root, "p/use.go", "package p\nimport \"example.com/closure/dep\"\nfunc Use() int {\n x := dep.Outer{}.Pick()\n return x.N\n}\n")
	writeFile(t, root, "dep/dep.go", "package dep\ntype Left struct{N int}\ntype Right struct{N int}\ntype Inner struct{}\ntype Outer struct{Inner}\nfunc (Inner) Pick() Right {return Right{2}}\n")
	writeFile(t, root, "dep/override.go", "package dep\nfunc (Outer) Pick() Left {return Left{1}}\n")
	demandListingDuringEdit(t, root, nil, func() { require.NoError(t, os.Remove(filepath.Join(root, "dep", "override.go"))) })
}

func TestDemandClosureTransientReplacement(t *testing.T) {
	dir := resolvedTempDir(t)
	root := filepath.Join(dir, "main")
	writeFile(t, root, "p/use.go", "package p\nimport \"example.com/dep\"\nfunc Use() int {\n x := dep.Pick()\n return x.N\n}\n")
	for _, name := range []string{"Left", "Right"} {
		writeFile(t, dir, name+"/go.mod", "module example.com/dep\n\ngo 1.24\n")
		writeFile(t, dir, name+"/dep.go", "package dep\ntype "+name+" struct{N int}\nfunc Pick() "+name+" { return "+name+"{1} }\n")
	}
	replace := func(name string) {
		writeFile(t, root, "go.mod", "module example.com/closure\n\ngo 1.24\n\nrequire example.com/dep v0.0.0\nreplace example.com/dep => ../"+name+"\n")
	}
	replace("Right")
	demandListingDuringEdit(t, root, func() { replace("Left") }, func() { replace("Right") })
}

func TestDemandClosureLeavesTargetedListingInFlight(t *testing.T) {
	root, p, release, passLists, helperLists := targetedWaitFixture(t, false)
	defer close(release)
	require.Equal(t, 1, helperLists())
	outcome := p.PrepareCheckoutClosure(t.Context(), root, []string{filepath.Join(root, "helper", "helper.go")}, cachedScope)
	require.Equal(t, demandClosureBusy, outcome)
	require.Zero(t, passLists(), "do not cancel and duplicate the targeted listing")
}

func TestDemandClosureYieldsToForeground(t *testing.T) {
	root := typecheckCacheFixture(t)
	other := typecheckCacheFixture(t)
	p := newTestProvider(t)
	t.Cleanup(func() { _ = p.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	entered, drain, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	listingCtx := make(chan context.Context, 1)
	p.packagesLoad = func(cfg *packages.Config, patterns ...string) ([]*packages.Package, error) {
		if cfg.Mode&packages.NeedExportFile != 0 {
			select {
			case listingCtx <- cfg.Context:
				close(entered)
				<-drain
				return nil, cfg.Context.Err()
			default:
			}
		}
		return packages.Load(cfg, patterns...)
	}
	go func() {
		defer close(done)
		p.PrepareCheckoutClosure(ctx, root, []string{filepath.Join(root, "helper", "helper.go")}, cachedScope)
	}()
	defer func() { cancel(); close(drain); <-done }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("preparation did not start")
	}
	require.Equal(t, demandClosureBusy, p.PrepareCheckoutClosure(ctx, other, []string{filepath.Join(other, "helper", "helper.go")}, cachedScope), "one speculative listing across checkouts")
	// The listing stays in cleanup even after cancellation. The pass must
	// acquire this state's lock and obtain its own compiler result meanwhile.
	passCtx := semantic.WithCheckoutCompilerScope(ctx, cachedScope)
	g := helperHandle()
	result, err := p.EnrichRepoContext(passCtx, g, "", root, nil)
	require.NoError(t, err)
	require.NoError(t, ctx.Err())
	require.ErrorIs(t, (<-listingCtx).Err(), context.Canceled)
	require.NotNil(t, result.Compiler)
	require.Contains(t, scopeOutput(t, g, p), "binding helper/helper.go:10:w=Wrapped")
}
