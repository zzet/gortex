package gitcmd

import (
	"context"
	"os/exec"
	"time"

	"github.com/zzet/gortex/internal/viewmetrics"
)

func runProcess(ctx context.Context, dir string, cmd *exec.Cmd) error {
	if err := acquireProcess(ctx, dir); err != nil {
		return err
	}
	defer gitSlots.release()
	return runWithSlot(ctx, cmd)
}

// RunCommand prepares and executes a finite command with caller-configured
// streams. It preserves exec's error contract and keeps the same permit
// from policy preparation through Wait.
func RunCommand(ctx context.Context, dir string, args []string, configure func(*exec.Cmd)) error {
	if err := acquireProcess(ctx, dir); err != nil {
		return err
	}
	defer gitSlots.release()
	cmd, err := preparedCommand(ctx, dir, nil, args, true)
	if err != nil {
		return err
	}
	configure(cmd)
	return runWithSlot(ctx, cmd)
}

// StartOwned starts a command returned by Command or CommandEnv whose caller
// owns its pipes and Wait. Set up pipes in prepare, which runs only after
// admission. The permit protects startup only, so a persistent cat-file
// child can stay idle in a pool while finite commands use the slots.
func StartOwned(ctx context.Context, dir string, cmd *exec.Cmd, prepare func() error) error {
	if err := acquireProcess(ctx, dir); err != nil {
		return err
	}
	defer gitSlots.release()
	// Owned children may use a different lifetime context than the waiter.
	if err := ctx.Err(); err != nil {
		return err
	}
	if prepare != nil {
		if err := prepare(); err != nil {
			return err
		}
	}
	return startMeasured(ctx, cmd)
}

func acquireProcess(ctx context.Context, dir string) error {
	since := time.Now()
	if err := gitSlots.acquire(ctx, dir); err != nil {
		return err
	}
	viewmetrics.ObserveGitWait(time.Since(since), string(ClassFromContext(ctx)))
	return nil
}

func runWithSlot(ctx context.Context, cmd *exec.Cmd) error {
	if err := startMeasured(ctx, cmd); err != nil {
		return err
	}
	return cmd.Wait()
}

func startMeasured(ctx context.Context, cmd *exec.Cmd) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	viewmetrics.Count(viewmetrics.GitSpawnTotal, string(ClassFromContext(ctx)))
	return nil
}

type hardeningSlotKey struct{}

// runHardeningProcess borrows the operation's permit when it already holds
// one. The policy fan-out can do file work concurrently, but only one of its
// Git subprocesses can occupy that permit. No worker reacquires the global
// limiter or survives preparation of the command it is protecting.
func runHardeningProcess(ctx context.Context, dir string, cmd *exec.Cmd) error {
	slot, _ := ctx.Value(hardeningSlotKey{}).(chan struct{})
	if slot == nil {
		return runProcess(ctx, dir, cmd)
	}
	since := time.Now()
	select {
	case slot <- struct{}{}:
		defer func() { <-slot }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	viewmetrics.ObserveGitWait(time.Since(since), string(ClassFromContext(ctx)))
	return runWithSlot(ctx, cmd)
}
