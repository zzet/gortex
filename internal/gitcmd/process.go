package gitcmd

import (
	"context"
	"os/exec"
	"time"

	"github.com/zzet/gortex/internal/viewmetrics"
)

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

// StartOwned starts a statically hardened command whose caller owns its
// pipes and Wait. Set up pipes in prepare, which runs only after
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
	countSpawn(ctx)
	return nil
}

type hardeningSlotKey struct{}

// runHardeningProcess borrows the permit held by driverOverrides. Only
// one Git child can occupy the permit, and borrowed waits never enter the
// process-wide admission distribution.
func runHardeningProcess(ctx context.Context, cmd *exec.Cmd) error {
	slot := ctx.Value(hardeningSlotKey{}).(chan struct{})
	select {
	case slot <- struct{}{}:
		defer func() { <-slot }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return runWithSlot(ctx, cmd)
}
