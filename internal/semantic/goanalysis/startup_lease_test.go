package goanalysis

import (
	"context"
	"errors"
	"go/types"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"

	"github.com/zzet/gortex/internal/semantic"
)

// Startup's own enrichment compiles one program at a time, preempting the
// background listings first; an edit load beside it is admitted at once and
// preempts nothing outside its own module directory.
func TestStartupLeaseSerializesStartupLoadsButNotEdits(t *testing.T) {
	p := &Provider{heavyGate: make(chan struct{}, 2), largeGate: make(chan struct{}, 1)}
	startup := semantic.WithStartupCompile(context.Background())

	var otherCancelled atomic.Bool
	p.warm.entries = map[string]*checkoutWarmup{
		"/other": {loadDir: "/other", cancel: func() { otherCancelled.Store(true) }},
	}
	releaseEdit, err := p.acquireHeavy(context.Background(), false)
	require.NoError(t, err)
	require.False(t, otherCancelled.Load(), "an edit load must not preempt another directory's warm-up")
	releaseEdit()

	releaseFirst, err := p.acquireHeavy(startup, false)
	require.NoError(t, err)
	require.True(t, otherCancelled.Load(), "startup's load preempts the background listings before it waits")

	ctx, cancel := context.WithTimeout(startup, 20*time.Millisecond)
	defer cancel()
	if release, err := p.acquireHeavy(ctx, false); !errors.Is(err, context.DeadlineExceeded) {
		if err == nil {
			release()
		}
		t.Fatalf("second startup load: err = %v, want it queued behind the first", err)
	}

	end := p.BeginStartupWarmup()
	listCtx, listCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer listCancel()
	if _, release, err := p.acquireStartupListing(listCtx); !errors.Is(err, context.DeadlineExceeded) {
		if err == nil {
			release()
		}
		t.Fatalf("background listing during startup: err = %v, want it queued behind startup's load", err)
	}

	releaseEdit, err = p.acquireHeavy(context.Background(), false)
	require.NoError(t, err, "an edit load must not wait behind startup's load")
	releaseEdit()

	releaseFirst()
	releaseSecond, err := p.acquireHeavy(startup, false)
	require.NoError(t, err)
	releaseSecond()

	end()
	end() // idempotent
	plain, release, err := p.acquireStartupListing(context.Background())
	require.NoError(t, err)
	release()
	require.False(t, startupWork(plain, p), "outside startup a listing takes no lease")
}

// Only work holding the startup lease runs a bounded go command; an edit
// load keeps the go command's defaults even while a startup window is open.
func TestStartupLeaseBoundsOnlyStartupGoCommands(t *testing.T) {
	p := newTestProvider(t)
	t.Cleanup(func() { require.NoError(t, p.Close()) })
	var cfgs []*packages.Config
	p.packagesLoad = func(cfg *packages.Config, _ ...string) ([]*packages.Package, error) {
		cfgs = append(cfgs, cfg)
		return nil, nil
	}
	end := p.BeginStartupWarmup()
	defer end()
	dir := t.TempDir()
	startup := semantic.WithStartupCompile(context.Background())

	_, err := p.loadCompilerProgram(startup, dir, nil, "./...")
	require.NoError(t, err)
	_, err = p.loadCompilerProgram(context.Background(), dir, nil, "./...")
	require.NoError(t, err)
	_, err = p.runListing(withStartupLease(context.Background(), p), dir, []string{"./..."}, []string{"-p=4"})
	require.NoError(t, err)
	_, err = p.runListing(context.Background(), dir, []string{"./..."}, []string{"-p=4"})
	require.NoError(t, err)
	require.Len(t, cfgs, 4)

	bounded := func(cfg *packages.Config) bool {
		return slices.Contains(cfg.BuildFlags, "-p=1") && len(cfg.Env) > 0 && cfg.Env[len(cfg.Env)-1] == "GOMAXPROCS=2"
	}
	require.True(t, bounded(cfgs[0]), "startup load: %v", cfgs[0].BuildFlags)
	require.False(t, bounded(cfgs[1]), "edit load: %v", cfgs[1].BuildFlags)
	require.Nil(t, cfgs[1].Env)
	require.True(t, bounded(cfgs[2]), "leased listing: %v", cfgs[2].BuildFlags)
	require.NotContains(t, cfgs[2].BuildFlags, "-p=4")
	require.Contains(t, cfgs[3].BuildFlags, "-p=4", "unleased listing keeps its own parallelism")

	for _, tc := range []struct {
		name      string
		flags     []string
		env       []string
		wantFlags []string
		wantProcs string
	}{
		{"split -p", []string{"-p", "8", "-trimpath"}, []string{"A=1"}, []string{"-p", "1", "-trimpath"}, "GOMAXPROCS=2"},
		{"no -p", []string{"-trimpath"}, []string{"GOMAXPROCS=16"}, []string{"-trimpath", "-p=1"}, "GOMAXPROCS=2"},
		{"already 1", []string{"-p=1"}, []string{"GOMAXPROCS=1"}, []string{"-p=1"}, "GOMAXPROCS=1"},
		{"invalid -p reaches go", []string{"-p=x"}, []string{"A=1"}, []string{"-p=x"}, "GOMAXPROCS=2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &packages.Config{BuildFlags: tc.flags, Env: tc.env}
			boundCompilerSubprocess(cfg)
			require.Equal(t, tc.wantFlags, cfg.BuildFlags)
			require.Equal(t, tc.wantProcs, cfg.Env[len(cfg.Env)-1])
		})
	}
}

func startupLeaseFixture(t *testing.T) (string, []*packages.Package) {
	t.Helper()
	root := resolvedTempDir(t)
	writeGoMod(t, root, "example.com/admission")
	var roots []*packages.Package
	for _, name := range []string{"first", "second"} {
		writeFile(t, root, name+"/a.go", "package "+name+"\ntype Value struct{}\nvar Binding = Value{}\n")
		file := filepath.Join(root, name, "a.go")
		roots = append(roots, &packages.Package{
			ID: "example.com/admission/" + name, PkgPath: "example.com/admission/" + name,
			Name: name, Dir: filepath.Dir(file), GoFiles: []string{file}, CompiledGoFiles: []string{file},
			Module:     &packages.Module{Path: "example.com/admission", Main: true, GoVersion: "1.21"},
			TypesSizes: types.SizesFor("gc", "arm64"),
		})
	}
	return root, roots
}

// While startup's pass holds the lease, a warm-up batch for a dirty package
// is queued behind it. A pass that meets that package cold lists it itself
// rather than waiting on the queued warm-up: startup's own pass (which the
// warm-up waits for) and an edit pass (which must not wait on startup work).
func TestStartupLeasePassListsInsteadOfWaitingForQueuedWarmup(t *testing.T) {
	for _, holder := range []string{"startup pass", "edit pass"} {
		t.Run(holder, func(t *testing.T) {
			root, roots := startupLeaseFixture(t)
			synctest.Test(t, func(t *testing.T) {
				p := newTestProvider(t)
				p.compilerGC = func() {}
				t.Cleanup(func() { require.NoError(t, p.Close()) })
				end := p.BeginStartupWarmup()
				defer end()
				startup := semantic.WithStartupCompile(t.Context())
				lease, err := p.acquireHeavy(startup, false)
				require.NoError(t, err)
				defer lease()
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				if holder == "startup pass" {
					ctx = semantic.WithStartupCompile(ctx)
				}
				parent, stop := context.WithCancel(t.Context())
				p.warm.ctx, p.warm.stop = parent, stop
				activity := &fakeForeground{}
				activity.touch(root)
				activity.set("checkout_build")
				p.warm.activity = activity
				p.warm.maxDeferral = time.Second
				e := &checkoutWarmup{
					loadDir: root, want: goManifestDigest(root), running: true, planned: true,
					queue: []string{roots[0].PkgPath, roots[1].PkgPath}, targeted: 2,
					targetDirs:    map[string]string{roots[0].PkgPath: roots[0].Dir, roots[1].PkgPath: roots[1].Dir},
					pending:       map[string]bool{roots[0].Dir: true, roots[1].Dir: true},
					deferredSince: time.Now().Add(-2 * time.Second),
				}
				p.warm.entries = map[string]*checkoutWarmup{root: e}
				var (
					mu    sync.Mutex
					flags [][]string
				)
				p.packagesLoad = func(cfg *packages.Config, _ ...string) ([]*packages.Package, error) {
					mu.Lock()
					flags = append(flags, cfg.BuildFlags)
					mu.Unlock()
					return roots[:1], nil
				}
				warmDone := make(chan struct{})
				go func() { p.runWarmup(e); close(warmDone) }()
				synctest.Wait()
				p.warm.mu.Lock()
				inflight := e.inflight[roots[0].Dir]
				p.warm.mu.Unlock()
				require.True(t, inflight)
				mu.Lock()
				require.Empty(t, flags, "the warm-up is queued behind startup's lease")
				mu.Unlock()

				plan := planHandleRoots(root, root, "", map[string]struct{}{"first/a.go": {}}, cachedScope)
				stats := &semantic.CompilerCacheStats{}
				program, err := p.loadCheckoutProgramCached(ctx, root, goManifestDigest(root), plan, cachedScope, stats)
				if program.release != nil {
					program.release()
				}
				stop()
				<-warmDone

				require.NoError(t, err)
				require.Empty(t, program.bypass)
				require.Len(t, program.program.pkgs, 1)
				require.NotNil(t, program.program.pkgs[0].Types.Scope().Lookup("Value"))
				require.Empty(t, stats.TargetedWait)
				mu.Lock()
				defer mu.Unlock()
				require.Len(t, flags, 1, "only the pass listed")
				require.Equal(t, holder == "startup pass", slices.Contains(flags[0], "-p=1"),
					"only startup's own listing is bounded: %v", flags[0])
			})
		})
	}
}

// A background listing waiting for the startup lease is not a stalled
// compile: the wait must not escalate it to normal priority.
func TestStartupLeaseWaitDoesNotConsumeListingStallTime(t *testing.T) {
	root, roots := startupLeaseFixture(t)
	synctest.Test(t, func(t *testing.T) {
		p := newTestProvider(t)
		t.Cleanup(func() { require.NoError(t, p.Close()) })
		end := p.BeginStartupWarmup()
		defer end()
		lease, err := p.acquireHeavy(semantic.WithStartupCompile(t.Context()), false)
		require.NoError(t, err)
		p.warm.stall = time.Second
		parent, stop := context.WithCancel(t.Context())
		p.warm.ctx, p.warm.stop = parent, stop
		defer stop()
		e := &checkoutWarmup{loadDir: root, want: goManifestDigest(root), running: true, planned: true, queue: []string{roots[0].PkgPath}}
		p.warm.entries = map[string]*checkoutWarmup{root: e}
		var calls atomic.Int32
		dispatched := make(chan struct{})
		p.packagesLoad = func(cfg *packages.Config, _ ...string) ([]*packages.Package, error) {
			calls.Add(1)
			close(dispatched)
			<-cfg.Context.Done()
			return nil, cfg.Context.Err()
		}
		done := make(chan struct{})
		go func() { p.runWarmup(e); close(done) }()
		synctest.Wait()
		time.Sleep(3 * p.warm.stall)
		synctest.Wait()
		p.warm.mu.Lock()
		escalations := e.status.Escalations
		p.warm.mu.Unlock()
		before := calls.Load()
		lease()
		<-dispatched
		stop()
		<-done
		require.Zero(t, before)
		require.Zero(t, escalations)
		require.EqualValues(t, 1, calls.Load())
	})
}

// The startup export preparation runs under the semantic manager's own
// startup slot: it is bounded like other startup work but does not wait for
// the startup lease, so its deadline is not spent behind another pass.
func TestStartupExportPreparationIsBoundedWithoutTheLease(t *testing.T) {
	root, _ := startupLeaseFixture(t)
	p := newTestProvider(t)
	t.Cleanup(func() { require.NoError(t, p.Close()) })
	var cfgs []*packages.Config
	p.packagesLoad = func(cfg *packages.Config, _ ...string) ([]*packages.Package, error) {
		cfgs = append(cfgs, cfg)
		return nil, nil
	}
	startup := semantic.WithStartupCompile(context.Background())
	lease, err := p.acquireHeavy(startup, false)
	require.NoError(t, err)
	defer lease()

	ctx, cancel := context.WithTimeout(startup, 5*time.Second)
	defer cancel()
	require.NoError(t, p.PrepareFileExportsContext(ctx, "", root, []string{"first/a.go"}))
	require.NoError(t, p.PrepareFileExportsContext(context.Background(), "", root, []string{"first/a.go"}))
	require.Len(t, cfgs, 2)
	require.Contains(t, cfgs[0].BuildFlags, "-p=1")
	require.Equal(t, "GOMAXPROCS=2", cfgs[0].Env[len(cfgs[0].Env)-1])
	require.NotContains(t, cfgs[1].BuildFlags, "-p=1")
	require.Nil(t, cfgs[1].Env)
}
