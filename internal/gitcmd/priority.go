package gitcmd

import (
	"context"
	"sync/atomic"

	"github.com/zzet/gortex/internal/pathkey"
)

// Class distinguishes foreground Git calls from background work.
type Class string

const (
	Background  Class = "background"
	Interactive Class = "interactive"
)

type classKey struct{}
type checkoutKey struct{}
type spawnCounterKey struct{}

// WithClass sets the Git admission class for calls using ctx. Unmarked
// contexts use Background.
func WithClass(ctx context.Context, class Class) context.Context {
	return context.WithValue(ctx, classKey{}, class)
}

// ClassFromContext returns the Git admission class, defaulting to Background.
func ClassFromContext(ctx context.Context) Class {
	if ctx == nil {
		return Background
	}
	if class, _ := ctx.Value(classKey{}).(Class); class == Interactive {
		return Interactive
	}
	return Background
}

// WithCheckout groups Git calls by checkout for background admission.
// Without a key, Run uses the checkout directory it was given.
func WithCheckout(ctx context.Context, checkout string) context.Context {
	return context.WithValue(ctx, checkoutKey{}, checkout)
}

func checkoutFromContext(ctx context.Context, dir string) string {
	if checkout, _ := ctx.Value(checkoutKey{}).(string); checkout != "" {
		return checkout
	}
	if dir == "" {
		return ""
	}
	return pathkey.IdentityKey(dir)
}

// WithSpawnCounter makes every Git process started with ctx (or a context
// derived from it) add one to counter, so one unit of work can count its own
// spawns. Counting is one context lookup and an atomic add: no allocation and
// no lock on the spawn path.
func WithSpawnCounter(ctx context.Context, counter *atomic.Int64) context.Context {
	return context.WithValue(ctx, spawnCounterKey{}, counter)
}

func countSpawn(ctx context.Context) {
	if ctx == nil {
		return
	}
	if counter, _ := ctx.Value(spawnCounterKey{}).(*atomic.Int64); counter != nil {
		counter.Add(1)
	}
}
