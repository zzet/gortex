//go:build unix

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/platform"
)

type queryMicroChild struct {
	done           chan struct{}
	cancel         context.CancelFunc
	pid            int
	pgid           int
	stdout, stderr []byte
	err            error
	owner          platform.ProcessIdentity
	descendant     platform.ProcessIdentity
}

func startQueryMicroChild(t *testing.T, mode string) *queryMicroChild {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ready := filepath.Join(t.TempDir(), "ready")
	ctx, cancel := context.WithCancel(context.Background())
	ctx = context.WithValue(ctx, queryMicroDiagnosticsKey{}, true)
	child := &queryMicroChild{done: make(chan struct{}), cancel: cancel}
	go func() {
		child.stdout, child.stderr, child.err = executeMicroProcess(ctx, binary,
			[]string{"-test.run=^TestQueryMicroCaptureHelper$", "--", ready}, filepath.Dir(ready),
			append(os.Environ(), "PERF_QUERY_CAPTURE_HELPER="+mode, "GODEBUG=asyncpreemptoff=0,gctrace=0", "GOTRACEBACK=none"))
		close(child.done)
	}()
	t.Cleanup(func() {
		cancel()
		killRunningQueryFixture(child.descendant)
		select {
		case <-child.done:
			return
		case <-time.After(15 * time.Second):
		}
		killRunningQueryFixture(child.owner)
		select {
		case <-child.done:
		case <-time.After(5 * time.Second):
			t.Error("query diagnostic child was not joined")
		}
	})
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for child.pid == 0 {
		select {
		case <-child.done:
			t.Fatalf("query helper exited before ready: %v\n%s", child.err, child.stderr)
		case <-deadline.C:
			t.Fatal("query helper did not become ready")
		case <-ticker.C:
			data, err := os.ReadFile(ready)
			if err == nil {
				child.pid, _ = strconv.Atoi(strings.TrimSpace(string(data)))
			}
		}
	}
	child.pgid, err = syscall.Getpgid(child.pid)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		if child.pgid != child.pid {
			t.Fatalf("query did not own its process group: pid=%d pgid=%d", child.pid, child.pgid)
		}
		child.owner = captureRunningQueryFixture(t, child.pid, child.pgid)
		if mode == "descendants" {
			data, err := os.ReadFile(ready + ".child")
			if err != nil {
				t.Fatal(err)
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil || pid <= 0 || pid == child.pid {
				t.Fatalf("invalid query descendant receipt: %q", data)
			}
			child.descendant = captureRunningQueryFixture(t, pid, child.pgid)
		}
	}
	return child
}

func captureRunningQueryFixture(t *testing.T, pid, pgid int) platform.ProcessIdentity {
	t.Helper()
	identity, err := platform.CaptureProcessIdentity(pid)
	if err != nil {
		t.Fatal(err)
	}
	if observed, err := syscall.Getpgid(pid); err != nil || observed != pgid {
		t.Fatalf("query fixture PID %d is outside the owned process group: pgid=%d, err=%v", pid, observed, err)
	}
	if running, err := identity.Running(); err != nil || !running {
		t.Fatalf("query fixture PID %d was not observed running: %v", pid, err)
	}
	return identity
}

func killRunningQueryFixture(identity platform.ProcessIdentity) {
	if identity.PID() > 0 {
		if running, err := identity.Running(); err == nil && running {
			_ = identity.Kill()
		}
	}
}

func queryFixtureExitState(running bool, err error) error {
	if err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("owned process state is unknown: %w", err)
	}
	if running {
		return errors.New("owned process is still running")
	}
	return nil
}

func joinQueryMicroChild(t *testing.T, child *queryMicroChild) {
	t.Helper()
	select {
	case <-child.done:
	case <-time.After(20 * time.Second):
		t.Fatal("query child exceeded bounded capture cleanup")
	}
	if !errors.Is(child.err, context.Canceled) {
		t.Fatalf("expired query was not failed evidence: %v", child.err)
	}
	if child.owner.PID() > 0 {
		if err := queryFixtureExitState(child.owner.Running()); err != nil {
			t.Fatalf("query child remains after join: %v", err)
		}
	} else if err := syscall.Kill(child.pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("query child remains after join: %v", err)
	}
}

func TestQueryMicroTimeoutRetainsGoStackAndGC(t *testing.T) {
	child := startQueryMicroChild(t, "stack")
	child.cancel()
	joinQueryMicroChild(t, child)
	if !strings.Contains(string(child.stderr), "SIGQUIT") || !strings.Contains(string(child.stderr), "goroutine ") {
		t.Fatalf("query timeout lost Go stack: %s", child.stderr)
	}
	if !strings.Contains(string(child.stderr), "TestQueryMicroCaptureHelper") {
		t.Fatal("stack did not come from the actual owned benchmark helper")
	}
	if !strings.Contains(string(child.stderr), "gc ") {
		t.Fatalf("query timeout lost GC evidence: %s", child.stderr)
	}
}

func TestQueryMicroLateZeroExitStillFails(t *testing.T) {
	child := startQueryMicroChild(t, "zero")
	child.cancel()
	joinQueryMicroChild(t, child)
	if !strings.Contains(string(child.stdout), "quit handled; zero exit") {
		t.Fatalf("owned child did not receive timeout stack request: %s", child.stdout)
	}
}

func TestQueryMicroIgnoringQuitHasBoundedFailedExit(t *testing.T) {
	child := startQueryMicroChild(t, "ignore")
	started := time.Now()
	child.cancel()
	joinQueryMicroChild(t, child)
	if elapsed := time.Since(started); elapsed < 9*time.Second || elapsed > 15*time.Second {
		t.Fatalf("query capture grace changed or was unbounded: %s", elapsed)
	}
}

func TestQueryMicroTimeoutReapsOwnedDescendants(t *testing.T) {
	child := startQueryMicroChild(t, "descendants")
	if child.pgid != child.pid {
		t.Errorf("query did not own its process group: pid=%d pgid=%d", child.pid, child.pgid)
	}
	child.cancel()
	joinQueryMicroChild(t, child)
	if child.descendant.PID() > 0 {
		if err := queryFixtureExitState(child.descendant.Running()); err != nil {
			t.Fatalf("query descendant PID %d did not exit: %v; query result: %v", child.descendant.PID(), err, child.err)
		}
	}
	if runtime.GOOS == "darwin" {
		// This fixture starts exactly one verified descendant. Its native
		// process state supplies exit evidence while the OS reaps it.
		return
	}
	if err := syscall.Kill(-child.pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("owned descendant group survived failed query cleanup: %v", err)
	}
}

func TestQueryMicroOwnedExitRequiresKnownProcessState(t *testing.T) {
	for _, tc := range []struct {
		name    string
		running bool
		err     error
		fail    bool
	}{
		{name: "running", running: true, fail: true},
		{name: "exited"},
		{name: "absent", err: os.ErrProcessDone},
		{name: "inaccessible", err: syscall.EPERM, fail: true},
		{name: "reused", err: platform.ErrProcessIdentityChanged, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := queryFixtureExitState(tc.running, tc.err); (err != nil) != tc.fail {
				t.Fatalf("unexpected owned process exit verdict: %v", err)
			}
		})
	}
}

func TestQueryMicroSuccessPreservesDebugSettings(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, queryMicroDiagnosticsKey{}, true)
	stdout, stderr, err := executeMicroProcess(ctx, binary, []string{"-test.run=^TestQueryMicroCaptureHelper$"}, t.TempDir(),
		append(os.Environ(), "PERF_QUERY_CAPTURE_HELPER=success", "GODEBUG=asyncpreemptoff=0,gctrace=0", "GOTRACEBACK=none"))
	if err != nil {
		t.Fatalf("normal query failed: %v\n%s", err, stderr)
	}
	if !strings.Contains(string(stdout), "asyncpreemptoff=0,gctrace=1|all") || !strings.Contains(string(stderr), "gc ") {
		t.Fatalf("query diagnostics lost existing debug settings or GC evidence: %s\n%s", stdout, stderr)
	}
}

// A deadline callback can lose a scheduling race with a successful child exit.
// Keep Done/Err undelivered to exercise that race without waiting two minutes.
type delayedQueryDeadline struct {
	context.Context
	deadline time.Time
}

func (c delayedQueryDeadline) Deadline() (time.Time, bool) { return c.deadline, true }

func TestQueryMicroLateDeadlineCallbackStillFails(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx := delayedQueryDeadline{
		Context: context.WithValue(context.Background(), queryMicroDiagnosticsKey{}, true),
		// The child must finish after the deadline regardless of startup speed.
		// Done and Err still deliberately remain undelivered.
		deadline: time.Now().Add(-time.Millisecond),
	}
	stdout, stderr, err := executeMicroProcess(ctx, binary, []string{"-test.run=^TestQueryMicroCaptureHelper$"}, t.TempDir(),
		append(os.Environ(), "PERF_QUERY_CAPTURE_HELPER=success"))
	if !strings.Contains(string(stdout), "|all") {
		t.Fatalf("query helper did not reach its zero-exit path: %v\n%s\n%s", err, stdout, stderr)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("query passed after its original deadline while callback lagged: %v", err)
	}
}

func TestQueryMicroCaptureHelper(t *testing.T) {
	mode := os.Getenv("PERF_QUERY_CAPTURE_HELPER")
	if mode == "" {
		return
	}
	signal.Ignore(os.Interrupt)
	if mode == "success" {
		// runtime.GC wakes its waiter before the cycle prints its gctrace line
		// (runtime/mgc.go gcMarkTermination), so exiting right after one GC
		// can lose the line. The second GC cannot start until the first cycle
		// releases gcsema, which happens after the print.
		runtime.GC()
		runtime.GC()
		fmt.Println(os.Getenv("GODEBUG") + "|" + os.Getenv("GOTRACEBACK"))
		os.Exit(0)
	}
	if mode == "ignore" || mode == "descendants" || mode == "descendant" {
		signal.Ignore(syscall.SIGQUIT)
	}
	if mode == "descendant" {
		signal.Ignore(syscall.SIGTERM)
	}
	if mode == "descendants" {
		ready := os.Args[len(os.Args)-1]
		binary, err := os.Executable()
		if err != nil {
			os.Exit(2)
		}
		cmd := exec.Command(binary, "-test.run=^TestQueryMicroCaptureHelper$", "--", ready+".child")
		cmd.Env = append(os.Environ(), "PERF_QUERY_CAPTURE_HELPER=descendant")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Start(); err != nil {
			os.Exit(2)
		}
		deadline := time.Now().Add(5 * time.Second)
		for {
			if _, err := os.Stat(ready + ".child"); err == nil {
				break
			}
			if time.Now().After(deadline) {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
				os.Exit(2)
			}
			time.Sleep(10 * time.Millisecond)
		}
		go func() { _ = cmd.Wait() }()
	}
	if mode == "zero" {
		signals := make(chan os.Signal, 1)
		signal.Notify(signals, syscall.SIGQUIT)
		go func() {
			<-signals
			fmt.Println("quit handled; zero exit")
			os.Exit(0)
		}()
	}
	runtime.GC()
	if err := os.WriteFile(os.Args[len(os.Args)-1], []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		os.Exit(2)
	}
	for {
		time.Sleep(time.Minute)
	}
}
