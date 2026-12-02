// Package gitcmd is the single chokepoint every git shell-out routes
// through. A repository scan can fan out dozens of `git` invocations at
// once (per-file blame, per-tag ls-tree, per-commit log); left
// unbounded they thrash the disk and starve CPU. A package-global
// limiter caps the number of concurrent git subprocesses so
// the rest of the indexer keeps making progress.
//
// The limiter is process-wide. A finite operation holds a slot from policy
// preparation through exit. Its hardening lookups use that slot one at a
// time. An owned, long-lived stream holds a slot only through startup
// because its pool is responsible for closing it.
//
// Every invocation carries the repository-config hardening in harden.go:
// git run inside a checkout Gortex did not create must not execute a
// program that checkout's own config names.
//
// Run captures stdout and stderr separately and, on a non-nil exec
// error, wraps git's own stderr into the returned error so the failure
// reason survives. Callers that previously ignored git errors keep
// doing so by ignoring the returned err.
package gitcmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
)

var gitSlots = gitLimiter{limit: int(defaultConcurrency())}

// concurrencyEnv overrides the default limiter weight (a positive integer,
// capped at maxDefaultConcurrency*4).
const concurrencyEnv = "GORTEX_GIT_CONCURRENCY"

const maxDefaultConcurrency = 8

// defaultConcurrency returns the default semaphore weight: min(NumCPU, 8),
// unless GORTEX_GIT_CONCURRENCY names another positive weight.
//
// It follows the host's CPUs, not GOMAXPROCS: a git child is a separate
// process the kernel schedules on any CPU, and GOMAXPROCS bounds only this
// process's Go threads. A daemon run at GOMAXPROCS=1 used to get a weight of
// 1, so every git call in it — an edit's working-copy sample included —
// queued behind whichever other git child was running.
func defaultConcurrency() int64 {
	if raw := strings.TrimSpace(os.Getenv(concurrencyEnv)); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			return int64(min(n, maxDefaultConcurrency*4))
		}
	}
	return int64(max(1, min(runtime.NumCPU(), maxDefaultConcurrency)))
}

// SetConcurrency resizes the global git limiter. A value < 1 is clamped
// to 1. In-flight Git calls keep their slots when the limit is lowered.
func SetConcurrency(n int) {
	gitSlots.resize(max(n, 1))
}

// Run acquires a global slot (ctx-cancellable), runs
// `git [-C dir] <hardening> args...`, and on error wraps git's own stderr into the
// returned error. The acquire aborts before spawning the subprocess
// when ctx is already cancelled, returning ctx.Err().
//
// On a non-nil exec error, Run returns
// fmt.Errorf("git %s: %w: %s", args[0], err, bytes.TrimSpace(stderr)).
// When ctx has ended by the time git fails (as it has when its cancellation
// killed git), the error also wraps ctx.Err(). The captured stdout is always
// returned, even on error.
func Run(ctx context.Context, dir string, args ...string) ([]byte, error) {
	return run(ctx, dir, nil, nil, args...)
}

// RunEnv is Run with the given base environment. Git hardening is applied
// on top of it.
func RunEnv(ctx context.Context, dir string, env []string, args ...string) ([]byte, error) {
	return run(ctx, dir, env, nil, args...)
}

// RunIndexRefresh has Run's limiter, environment and output contract. On Unix,
// cancellation first lets Git remove its own index lock before bounded force
// termination. Windows retains the existing CommandContext termination policy.
func RunIndexRefresh(ctx context.Context, dir string, args ...string) ([]byte, error) {
	return run(ctx, dir, nil, configureIndexRefreshCancellation, args...)
}

// RunNoLazy has Run's limiter, context, output, and error contract, but
// forces Git's local-only read environment. It is for plumbing that walks
// immutable object graphs where a promisor lookup must fail locally instead
// of fetching from a remote.
func RunNoLazy(ctx context.Context, dir string, args ...string) ([]byte, error) {
	return run(ctx, dir, noLazyGitEnv(), nil, args...)
}

func run(ctx context.Context, dir string, env []string, configure func(*exec.Cmd), args ...string) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := acquireProcess(ctx, dir); err != nil {
		return nil, err
	}
	defer gitSlots.release()

	cmd, err := preparedCommand(ctx, dir, env, args, true)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(err, ctxErr) {
			return nil, ctxErr
		}
		return nil, err
	}
	if configure != nil {
		configure(cmd)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := runWithSlot(ctx, cmd); err != nil {
		if ctxErr := ctx.Err(); cmd.Process == nil && ctxErr != nil && errors.Is(err, ctxErr) {
			return nil, ctxErr
		}
		name := "git"
		if len(args) > 0 {
			name = args[0]
		}
		if env == nil {
			noteMissingObjects(dir, stderr.Bytes())
		}
		// A child the context killed exits on the signal, and exec reports
		// that exit status, not ctx.Err(). Wrap both, so a caller can tell its
		// own cancellation from a git failure and still read the exit status.
		if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(err, ctxErr) {
			return stdout.Bytes(), fmt.Errorf("git %s: %w: %s (%w)", name, err, bytes.TrimSpace(stderr.Bytes()), ctxErr)
		}
		return stdout.Bytes(), fmt.Errorf("git %s: %w: %s", name, err, bytes.TrimSpace(stderr.Bytes()))
	}
	return stdout.Bytes(), nil
}

var fixedNoLazyGitEnv = []string{
	"GIT_NO_LAZY_FETCH=1",
	"GIT_TERMINAL_PROMPT=0",
	"GIT_OPTIONAL_LOCKS=0",
}

func noLazyGitEnv() []string {
	base := os.Environ()
	env := make([]string, 0, len(base)+len(fixedNoLazyGitEnv))
	for _, entry := range base {
		key, _, ok := strings.Cut(entry, "=")
		if ok && isFixedNoLazyGitEnvKey(key) {
			continue
		}
		env = append(env, entry)
	}
	return append(env, fixedNoLazyGitEnv...)
}

func isFixedNoLazyGitEnvKey(key string) bool {
	for _, entry := range fixedNoLazyGitEnv {
		fixedKey, _, _ := strings.Cut(entry, "=")
		if key == fixedKey {
			return true
		}
	}
	return false
}

// Output is the one-shot convenience: it runs Run and returns
// strings.TrimSpace(stdout) for callers that ignore stderr framing.
func Output(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := Run(ctx, dir, args...)
	return string(bytes.TrimSpace(out)), err
}
