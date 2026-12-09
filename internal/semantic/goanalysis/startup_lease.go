package goanalysis

import (
	"context"
	"os"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/tools/go/packages"

	"github.com/zzet/gortex/internal/semantic"
)

// The startup lease bounds the compiler work of a daemon start, which
// otherwise runs a cold compile at full parallelism while the daemon is also
// parsing and resolving. Startup's own enrichment passes (a context marked
// with semantic.WithStartupCompile, admitted through acquireHeavy) and, while
// a startup window is open, the background warm-up listings and export relists
// share one lease, so they compile one program at a time. Every go command of
// startup work runs with -p=1 and GOMAXPROCS=2, including the startup export
// preparation, which the semantic manager already runs one at a time and which
// takes no lease, so its own deadline is not spent waiting behind a pass.
// Loads for edits and the watcher take neither the lease nor the bound: the
// edit loop keeps its priority over startup work.

// startupLeaseKey marks a context whose listing holds p's startup lease.
type startupLeaseKey struct{}

// BeginStartupWarmup opens a daemon startup window and returns its idempotent
// end. While a window is open the background listings take the startup lease.
// A listing that holds the lease keeps it until its go command returns.
func (p *Provider) BeginStartupWarmup() func() {
	p.warm.startup.Add(1)
	return sync.OnceFunc(func() { p.warm.startup.Add(-1) })
}

// startupWindow reports whether a daemon startup window is open.
func (p *Provider) startupWindow() bool { return p.warm.startup.Load() > 0 }

func withStartupLease(ctx context.Context, p *Provider) context.Context {
	return context.WithValue(ctx, startupLeaseKey{}, p)
}

// startupWork reports whether work under ctx is startup's: startup's own
// enrichment (marked by the caller) or a background listing holding p's
// startup lease.
func startupWork(ctx context.Context, p *Provider) bool {
	if semantic.StartupCompile(ctx) {
		return true
	}
	held, _ := ctx.Value(startupLeaseKey{}).(*Provider)
	return held == p
}

// startupLeaseContended reports whether a warm-up listing a pass under ctx
// would wait for may itself be waiting for the startup lease: a startup
// window is open (the listing queues behind startup's enrichment, so an edit
// would wait on startup work), or the pass is startup's own (it holds the
// lease the listing waits for).
func (p *Provider) startupLeaseContended(ctx context.Context) bool {
	return p.startupWindow() || startupWork(ctx, p)
}

// acquireStartupLease takes the startup lease. Startup's own enrichment
// (preempt) first cancels the background listings, one of which may hold the
// lease; a listing waiting for the lease does not cancel anything.
func (p *Provider) acquireStartupLease(ctx context.Context, preempt bool) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if preempt {
		r := &p.warm
		r.mu.Lock()
		r.preemptListingsLocked("")
		r.mu.Unlock()
	}
	p.stateMu.Lock()
	if p.startupGate == nil {
		p.startupGate = make(chan struct{}, 1)
	}
	gate := p.startupGate
	p.stateMu.Unlock()
	select {
	case gate <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	// A listing preempted while it waited may still win the lease; it must
	// not start its go command.
	if err := ctx.Err(); err != nil {
		<-gate
		return nil, err
	}
	return sync.OnceFunc(func() { <-gate }), nil
}

// boundStartupCompiler bounds cfg's go command for startup work; every other
// load keeps the go command's defaults.
func boundStartupCompiler(ctx context.Context, p *Provider, cfg *packages.Config) {
	if startupWork(ctx, p) {
		boundCompilerSubprocess(cfg)
	}
}

// boundCompilerSubprocess caps the go command of cfg at one package build at
// a time (-p=1, replacing a larger -p) and its Go runtime at two threads
// (GOMAXPROCS=2, or 1 when the environment already asks for 1). Only the
// child's environment changes, never the daemon's.
func boundCompilerSubprocess(cfg *packages.Config) {
	flags := append([]string(nil), cfg.BuildFlags...)
	hasParallelism := false
	for i := 0; i < len(flags); i++ {
		switch flag := flags[i]; {
		case flag == "-p":
			hasParallelism = true
			if i+1 < len(flags) {
				i++
				if n, err := strconv.Atoi(flags[i]); err == nil && n > 1 {
					flags[i] = "1"
				}
			}
		case strings.HasPrefix(flag, "-p="):
			hasParallelism = true
			if n, err := strconv.Atoi(strings.TrimPrefix(flag, "-p=")); err == nil && n > 1 {
				flags[i] = "-p=1"
			}
		}
	}
	if !hasParallelism {
		flags = append(flags, "-p=1")
	}
	cfg.BuildFlags = flags
	env := cfg.Env
	if env == nil {
		env = os.Environ()
	}
	procs := 2
	for _, entry := range env {
		if value, ok := strings.CutPrefix(entry, "GOMAXPROCS="); ok {
			procs = 2
			if n, err := strconv.Atoi(value); err == nil && n == 1 {
				procs = 1
			}
		}
	}
	cfg.Env = append(append([]string(nil), env...), "GOMAXPROCS="+strconv.Itoa(procs))
}
