package gitcmd

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/viewmetrics"
)

// withFakeGit installs a shell script named "git" at the front of PATH
// for the duration of the test and returns the directory it lives in.
// The script body is provided by the caller.
func withFakeGit(t *testing.T, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake-git shim is a POSIX shell script")
	}
	dir := t.TempDir()
	// Answer the lookups the hardening layer makes before a
	// worktree-touching command — an empty config, and "not a working tree"
	// for the submodule walk — so each test's body only sees the command
	// under test.
	script := "#!/bin/sh\nfor a; do case \"$a\" in --list) exit 0 ;; --show-toplevel|--git-path) exit 128 ;; esac; done\n" + body
	gitPath := filepath.Join(dir, "git")
	if err := os.WriteFile(gitPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake git: %v", err)
	}
	oldPath := os.Getenv("PATH")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+oldPath)
	return dir
}

// TestConcurrencyCapNeverExceeded launches N+k concurrent Run calls
// against a fake git that signals on start, blocks on a barrier, then
// exits. It asserts the number simultaneously in-flight never exceeds
// the configured concurrency cap.
func TestConcurrencyCapNeverExceeded(t *testing.T) {
	const cap = 3
	const callers = cap + 4

	// The fake git appends a "start" line to $TRACK, then spins until
	// $RELEASE exists, then appends a "stop" line. This lets the test
	// hold every spawned process open simultaneously and watch the
	// live count.
	dir := withFakeGit(t, `
echo "start $$" >> "$GITCMD_TRACK"
while [ ! -f "$GITCMD_RELEASE" ]; do
  sleep 0.005
done
echo "stop $$" >> "$GITCMD_TRACK"
exit 0
`)
	_ = dir

	trackFile := filepath.Join(t.TempDir(), "track")
	releaseFile := filepath.Join(t.TempDir(), "release")
	t.Setenv("GITCMD_TRACK", trackFile)
	t.Setenv("GITCMD_RELEASE", releaseFile)
	if err := os.WriteFile(trackFile, nil, 0o644); err != nil {
		t.Fatalf("seed track file: %v", err)
	}

	// Reset the limiter to a known cap, restore the default afterwards.
	SetConcurrency(cap)
	t.Cleanup(func() { SetConcurrency(int(defaultConcurrency())) })

	var inFlight int64
	var maxInFlight int64
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Run will block inside the fake git until releaseFile
			// appears; while blocked it holds a semaphore slot.
			_, _ = Run(context.Background(), "", "status")
		}()
	}

	// Sampler: while callers are blocked in the fake git, count the
	// processes that have logged "start" but not yet "stop" and track
	// the peak. We wait until cap processes are concurrently running
	// (proving the cap is reached) then release everyone.
	deadline := time.Now().Add(10 * time.Second)
	released := false
	for time.Now().Before(deadline) {
		starts, stops := countTrack(t, trackFile)
		cur := int64(starts - stops)
		atomic.StoreInt64(&inFlight, cur)
		if cur > atomic.LoadInt64(&maxInFlight) {
			atomic.StoreInt64(&maxInFlight, cur)
		}
		if !released && starts >= cap {
			// Cap-many processes are concurrently alive; release.
			if err := os.WriteFile(releaseFile, nil, 0o644); err != nil {
				t.Fatalf("write release file: %v", err)
			}
			released = true
		}
		if released && stops >= callers {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if !released {
		// Make sure no goroutine leaks if we timed out before reaching cap.
		_ = os.WriteFile(releaseFile, nil, 0o644)
	}
	wg.Wait()

	peak := atomic.LoadInt64(&maxInFlight)
	if peak > cap {
		t.Fatalf("concurrency cap exceeded: peak in-flight %d > cap %d", peak, cap)
	}
	if peak < 1 {
		t.Fatalf("expected at least one in-flight git process, saw %d", peak)
	}
}

// countTrack returns (#start lines, #stop lines) in the track file.
func countTrack(t *testing.T, path string) (int, int) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read track file: %v", err)
	}
	var starts, stops int
	for _, line := range strings.Split(string(data), "\n") {
		switch {
		case strings.HasPrefix(line, "start "):
			starts++
		case strings.HasPrefix(line, "stop "):
			stops++
		}
	}
	return starts, stops
}

// TestCancelBeforeAcquireDoesNotSpawn asserts that a Run with an
// already-cancelled context returns ctx.Err() and never spawns git.
func TestCancelBeforeAcquireDoesNotSpawn(t *testing.T) {
	var spawned int32
	withFakeGit(t, `
echo spawned >> "$GITCMD_SPAWN_LOG"
exit 0
`)
	spawnLog := filepath.Join(t.TempDir(), "spawn.log")
	t.Setenv("GITCMD_SPAWN_LOG", spawnLog)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel before calling Run

	out, err := Run(ctx, "", "status")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if len(out) != 0 {
		t.Fatalf("expected empty stdout on pre-cancel, got %q", out)
	}
	// The fake git, if it ran, would have created the spawn log.
	if _, statErr := os.Stat(spawnLog); statErr == nil {
		t.Fatalf("git was spawned despite cancelled context")
	}
	_ = atomic.LoadInt32(&spawned)
}

// TestCancelWhileHoldingOrWaitingForSlot asserts that when the limiter is
// saturated, a Run whose ctx is cancelled while waiting for a slot
// returns ctx.Err() and never spawns its own git, and that a Run whose ctx
// is cancelled while its git runs reports ctx.Err() beside git's exit
// status.
func TestCancelWhileHoldingOrWaitingForSlot(t *testing.T) {
	// The fake git runs until it is killed.
	withFakeGit(t, `
echo "start $$" >> "$GITCMD_TRACK"
for a; do case "$a" in --version) exit 0 ;; esac; done
while :; do
  sleep 0.005
done
`)
	trackFile := filepath.Join(t.TempDir(), "track")
	t.Setenv("GITCMD_TRACK", trackFile)
	if err := os.WriteFile(trackFile, nil, 0o644); err != nil {
		t.Fatalf("seed track file: %v", err)
	}

	SetConcurrency(1)
	t.Cleanup(func() { SetConcurrency(int(defaultConcurrency())) })

	// Saturate the single slot.
	holderCtx, cancelHolder := context.WithCancel(context.Background())
	defer cancelHolder()
	holderErr := make(chan error, 1)
	go func() {
		_, err := Run(holderCtx, "", "status")
		holderErr <- err
	}()
	// Wait until the holder is actually running git.
	waitForStarts(t, trackFile, 1, 5*time.Second)

	// Now a waiter whose ctx we cancel while it blocks on Acquire.
	const spawn = "gitcmd_spawn_total{class=interactive}"
	const wait = "gitcmd_wait_seconds{class=interactive}"
	before := viewmetrics.Read()
	ctx, cancel := context.WithCancel(WithClass(t.Context(), Interactive))
	waiterErr := make(chan error, 1)
	go func() {
		_, err := Run(ctx, "", "--version")
		waiterErr <- err
	}()
	// Confirm it reached the queue before cancellation.
	deadline := time.Now().Add(5 * time.Second)
	for {
		gitSlots.mu.Lock()
		queued := gitSlots.interactive.Len()
		gitSlots.mu.Unlock()
		if queued == 1 {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("Git call did not queue behind the running holder")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()

	select {
	case err := <-waiterErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("waiter: expected context.Canceled, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiter did not return after ctx cancel")
	}

	// Only the holder should have spawned git; the waiter must not.
	if starts, _ := countTrack(t, trackFile); starts != 1 {
		t.Fatalf("expected exactly 1 spawned git (the holder), saw %d", starts)
	}
	after := viewmetrics.Read()
	if after.Counters[spawn] != before.Counters[spawn] || after.Durations[wait] != before.Durations[wait] ||
		gitWaitBucketDelta(before, after, Interactive) != 0 {
		t.Fatal("canceled queue waiter counted as an admitted wait or a spawn")
	}

	// Cancel the holder while its git runs. exec kills the child and reports
	// only its exit status ("signal: killed"), which alone does not tell the
	// caller that its own context ended the command.
	cancelHolder()
	select {
	case err := <-holderErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("holder: expected context.Canceled, got %v", err)
		}
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("holder: git's exit status is not reachable: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("holder did not return after ctx cancel")
	}
	probe, stop := context.WithTimeout(WithClass(t.Context(), Interactive), 5*time.Second)
	defer stop()
	if _, err := Run(probe, "", "--version"); err != nil {
		t.Fatalf("Git slot was not reusable after both cancellations: %v", err)
	}
	after = viewmetrics.Read()
	if after.Counters[spawn] != before.Counters[spawn]+1 || after.Durations[wait].Count != before.Durations[wait].Count+1 ||
		gitWaitBucketDelta(before, after, Interactive) != 1 {
		t.Fatal("successful Git process after cancellation did not emit one admitted wait and one spawn")
	}
}

func gitWaitBucketDelta(before, after viewmetrics.Snapshot, class Class) int64 {
	prefix := "gitcmd_wait_buckets_total{class=" + string(class) + ",bucket_ms="
	var delta int64
	for key, count := range after.Counters {
		if strings.HasPrefix(key, prefix) {
			delta += count - before.Counters[key]
		}
	}
	return delta
}

func TestGitcmdWaitAndSpawnMetricsByClass(t *testing.T) {
	withFakeGit(t, "exit 0\n")
	for _, class := range []Class{Interactive, Background} {
		spawn := "gitcmd_spawn_total{class=" + string(class) + "}"
		wait := "gitcmd_wait_seconds{class=" + string(class) + "}"
		before := viewmetrics.Read()
		if _, err := Run(WithClass(t.Context(), class), "", "--version"); err != nil {
			t.Fatal(err)
		}
		after := viewmetrics.Read()
		if after.Counters[spawn] != before.Counters[spawn]+1 || after.Durations[wait].Count != before.Durations[wait].Count+1 {
			t.Errorf("%s Git start and admitted wait did not reach the registry", class)
		}
	}
}

func TestGitcmdStartFailureReleasesSlotWithoutCountingSpawn(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	SetConcurrency(1)
	t.Cleanup(func() { SetConcurrency(int(defaultConcurrency())) })
	ctx, cancel := context.WithTimeout(WithClass(t.Context(), Interactive), time.Second)
	defer cancel()
	const spawn = "gitcmd_spawn_total{class=interactive}"
	before := viewmetrics.Read().Counters[spawn]
	for range 2 {
		if _, err := Run(ctx, "", "--version"); !errors.Is(err, exec.ErrNotFound) {
			t.Fatalf("want Git lookup failure, got %v", err)
		}
	}
	if delta := viewmetrics.Read().Counters[spawn] - before; delta != 0 {
		t.Fatalf("counted %d failed starts as spawns", delta)
	}
}

func TestGitcmdHardeningLookupsAndCommandShareOneSlot(t *testing.T) {
	withFakeGit(t, "exit 0\n")
	SetConcurrency(1)
	t.Cleanup(func() { SetConcurrency(int(defaultConcurrency())) })
	ctx, cancel := context.WithTimeout(WithClass(t.Context(), Interactive), 5*time.Second)
	defer cancel()
	const spawn = "gitcmd_spawn_total{class=interactive}"
	const wait = "gitcmd_wait_seconds{class=interactive}"
	before := viewmetrics.Read()
	if _, err := Run(ctx, t.TempDir(), "status"); err != nil {
		t.Fatal(err)
	}
	after := viewmetrics.Read()
	starts := after.Counters[spawn] - before.Counters[spawn]
	waits := after.Durations[wait].Count - before.Durations[wait].Count
	if starts < 2 || waits != 1 {
		t.Fatalf("want one global admission and multiple process starts, got waits=%d starts=%d", waits, starts)
	}
	if got := gitWaitBucketDelta(before, after, Interactive); got != 1 {
		t.Fatalf("wait distribution has %d observations for one global admission", got)
	}
}

func TestGitcmdStandalonePreparationDoesNotOwnPolicyBeforeAdmission(t *testing.T) {
	withFakeGit(t, "exit 0\n")
	SetConcurrency(1)
	t.Cleanup(func() { SetConcurrency(int(defaultConcurrency())) })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	root := t.TempDir()
	var callers sync.WaitGroup
	held := false
	defer func() {
		cancel()
		if held {
			gitSlots.release()
		}
		callers.Wait()
	}()
	if err := gitSlots.acquire(ctx, root); err != nil {
		t.Fatal(err)
	}
	held = true
	before := viewmetrics.Read()
	// Scoped-only stream construction needs no policy lookup or permit.
	if _, err := Command(ctx, root, "cat-file", "--batch"); err != nil {
		t.Fatalf("static stream preparation waited for a permit: %v", err)
	}

	waitQueued := func(background, interactive int) {
		t.Helper()
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			gitSlots.mu.Lock()
			gotBackground, gotInteractive := gitSlots.rotation.Len(), gitSlots.interactive.Len()
			gitSlots.mu.Unlock()
			if gotBackground == background && gotInteractive == interactive {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatalf("queue = (%d, %d), want (%d, %d)", gotBackground, gotInteractive, background, interactive)
			case <-ticker.C:
			}
		}
	}
	prepared, run := make(chan error, 1), make(chan error, 1)
	callers.Go(func() {
		_, err := Command(ctx, root, "status", "--porcelain")
		prepared <- err
	})
	waitQueued(1, 0)
	callers.Go(func() {
		_, err := Run(WithClass(ctx, Interactive), root, "status", "--porcelain")
		run <- err
	})
	waitQueued(1, 1)
	gitSlots.release()
	held = false

	for _, caller := range []struct {
		name string
		done <-chan error
	}{{"interactive Run", run}, {"background Command", prepared}} {
		select {
		case err := <-caller.done:
			if err != nil {
				t.Fatalf("%s could not complete its shared policy lookup: %v", caller.name, err)
			}
		case <-ctx.Done():
			t.Fatalf("%s did not complete its shared policy lookup: %v", caller.name, ctx.Err())
		}
	}
	after := viewmetrics.Read()
	for _, class := range []Class{Interactive, Background} {
		key := "gitcmd_wait_seconds{class=" + string(class) + "}"
		if got := after.Durations[key].Count - before.Durations[key].Count; got != 1 {
			t.Errorf("%s emitted %d admissions, want 1", class, got)
		}
		if got := gitWaitBucketDelta(before, after, class); got != 1 {
			t.Errorf("%s emitted %d bucket observations, want 1", class, got)
		}
	}
}

func TestGitcmdOwnedStreamLeavesCapacityForFiniteCalls(t *testing.T) {
	withFakeGit(t, `
for a; do case "$a" in --version) exit 0 ;; esac; done
while :; do sleep 0.005; done
`)
	SetConcurrency(1)
	t.Cleanup(func() { SetConcurrency(int(defaultConcurrency())) })
	owner, stop := context.WithCancel(t.Context())
	defer stop()
	cmd, err := Command(owner, "", "cat-file", "--batch")
	if err != nil {
		t.Fatal(err)
	}
	if err := StartOwned(WithClass(t.Context(), Background), "", cmd, nil); err != nil {
		t.Fatal(err)
	}
	defer func() {
		stop()
		_ = cmd.Wait()
	}()
	probe, cancel := context.WithTimeout(WithClass(t.Context(), Interactive), 5*time.Second)
	defer cancel()
	if _, err := Run(probe, "", "--version"); err != nil {
		t.Fatalf("owned stream retained the finite command slot: %v", err)
	}
}

func waitForStarts(t *testing.T, path string, want int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if starts, _ := countTrack(t, path); starts >= want {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d git starts in %s", want, path)
}

// TestFailingGitSurfacesStderr asserts the wrapped error carries git's
// stderr and the failing subcommand name.
func TestFailingGitSurfacesStderr(t *testing.T) {
	withFakeGit(t, `
echo "fatal: not a git repository" 1>&2
exit 128
`)
	out, err := Run(context.Background(), "", "rev-parse", "HEAD")
	if err == nil {
		t.Fatal("expected error from failing git, got nil")
	}
	msg := err.Error()
	if !strings.Contains(msg, "fatal: not a git repository") {
		t.Fatalf("stderr not surfaced in error: %q", msg)
	}
	if !strings.Contains(msg, "git rev-parse") {
		t.Fatalf("subcommand name not in error: %q", msg)
	}
	// stdout is still returned (empty here).
	_ = out
}

// TestOutputTrimsAndCarriesError verifies Output trims stdout and
// propagates the wrapped error.
func TestOutputTrimsAndCarriesError(t *testing.T) {
	withFakeGit(t, `
for a; do last=$a; done
if [ "$last" = "ok" ]; then
  printf '  deadbeef\n\n'
  exit 0
fi
echo "boom" 1>&2
exit 1
`)
	got, err := Output(context.Background(), "", "ok")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "deadbeef" {
		t.Fatalf("Output did not trim: %q", got)
	}

	_, err = Output(context.Background(), "", "fail")
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("Output should surface stderr, got %v", err)
	}
}

// TestRunPassesDirAsDashC ensures the -C dir flag is prepended when a
// dir is supplied and omitted when it is empty.
func TestRunPassesDirAsDashC(t *testing.T) {
	withFakeGit(t, `
printf '%s\n' "$@" > "$GITCMD_ARGS"
exit 0
`)
	argsFile := filepath.Join(t.TempDir(), "args")
	t.Setenv("GITCMD_ARGS", argsFile)

	if _, err := Run(context.Background(), "/some/dir", "status"); err != nil {
		t.Fatalf("Run error: %v", err)
	}
	data, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read args file: %v", err)
	}
	lines := splitNonEmpty(string(data))
	want := append(append([]string{"-C", "/some/dir"}, staticConfig("status")...), "status")
	if !slices.Equal(lines, want) {
		t.Fatalf("args = %v, want %v", lines, want)
	}

	// Empty dir: no -C prefix.
	if _, err := Run(context.Background(), "", "status"); err != nil {
		t.Fatalf("Run error: %v", err)
	}
	data, _ = os.ReadFile(argsFile)
	lines = splitNonEmpty(string(data))
	if want := append(staticConfig("status"), "status"); !slices.Equal(lines, want) {
		t.Fatalf("empty-dir args = %v, want %v", lines, want)
	}
}

func splitNonEmpty(s string) []string {
	var out []string
	for _, p := range strings.Split(s, "\n") {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// TestSetConcurrencyClamps verifies SetConcurrency clamps sub-1 values
// to 1 and that defaultConcurrency stays within [1,8].
func TestSetConcurrencyClamps(t *testing.T) {
	t.Setenv(concurrencyEnv, "")
	t.Cleanup(func() { SetConcurrency(int(defaultConcurrency())) })
	for _, invalid := range []int{0, -5} {
		SetConcurrency(invalid)
		gitSlots.mu.Lock()
		got := gitSlots.limit
		gitSlots.mu.Unlock()
		if got != 1 {
			t.Errorf("SetConcurrency(%d) set limit %d, want 1", invalid, got)
		}
	}

	d := defaultConcurrency()
	if d < 1 || d > 8 {
		t.Fatalf("defaultConcurrency() = %d, want within [1,8]", d)
	}
}
