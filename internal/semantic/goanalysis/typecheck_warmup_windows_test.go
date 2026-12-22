//go:build windows

package goanalysis

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
	"golang.org/x/tools/go/packages"

	"github.com/zzet/gortex/internal/platform"
)

func buildWarmupFakeGoBinary(t *testing.T, dir string) string {
	t.Helper()
	modDir := filepath.Join(dir, "src-fakego")
	require.NoError(t, os.MkdirAll(modDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(modDir, "go.mod"), []byte("module example.com/fakego\n\ngo 1.21\n"), 0o600))
	const src = `package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"time"
)

func writeAtomic(path, content string) error {
	tmp := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func main() {
	blockFile := os.Getenv("GORTEX_TEST_BLOCK_FILE")
	if len(os.Args) >= 2 && os.Args[1] == "build" && blockFile != "" {
		if _, err := os.Stat(blockFile); err == nil {
			readyFile := os.Getenv("GORTEX_TEST_READY_FILE")
			if readyFile != "" {
				payload := fmt.Sprintf("GO_PID=%d\n", os.Getpid())
				if err := writeAtomic(readyFile, payload); err != nil {
					fmt.Fprintln(os.Stderr, err)
					os.Exit(4)
				}
			}
			time.Sleep(60 * time.Second)
			return
		}
	}

	realGo := os.Getenv("GORTEX_TEST_REAL_GO")
	if realGo == "" {
		fmt.Fprintln(os.Stderr, "missing GORTEX_TEST_REAL_GO")
		os.Exit(2)
	}
	cmd := exec.Command(realGo, os.Args[1:]...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code := exitErr.ExitCode()
			if code < 0 {
				code = 1
			}
			os.Exit(code)
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
`
	require.NoError(t, os.WriteFile(filepath.Join(modDir, "main.go"), []byte(src), 0o600))
	outExe := filepath.Join(dir, "go.exe")
	cmd := exec.Command("go", "build", "-mod=readonly", "-trimpath", "-buildvcs=false", "-o", outExe, ".")
	cmd.Dir = modDir
	cmd.Env = append(os.Environ(),
		"CGO_ENABLED=0",
		"GOOS="+runtime.GOOS,
		"GOARCH="+runtime.GOARCH,
		"GOFLAGS=-mod=readonly",
		"GOTOOLCHAIN=local",
		"GOWORK=off",
		"GO111MODULE=on",
		"GOPROXY=off",
	)
	platform.ConfigureBackgroundCommand(cmd)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "build fake go.exe failed:\n%s", string(out))
	return outExe
}

func waitWarmupReadyGoPID(t *testing.T, readyFile string) int {
	t.Helper()
	var raw []byte
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(readyFile)
		if err != nil {
			return false
		}
		raw = data
		return true
	}, 15*time.Second, 10*time.Millisecond, "timed out waiting for ready file %s", readyFile)
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		line = strings.TrimRight(line, "\r")
		if k, v, ok := strings.Cut(line, "="); ok && k == "GO_PID" {
			pid, err := strconv.Atoi(v)
			require.NoError(t, err, "GO_PID=%q", v)
			return pid
		}
	}
	t.Fatalf("ready file %s missing GO_PID: %q", readyFile, string(raw))
	return 0
}

func openWarmupTestProcessHandle(pid int) windows.Handle {
	if pid <= 0 {
		return 0
	}
	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		// Process already exited and was reaped.
		return 0
	}
	return h
}

func waitWarmupProcessExit(t *testing.T, h windows.Handle, timeout time.Duration) {
	t.Helper()
	if h == 0 {
		return
	}
	status, err := windows.WaitForSingleObject(h, uint32(timeout.Milliseconds()))
	require.NoError(t, err)
	require.Equal(t, uint32(windows.WAIT_OBJECT_0), status, "fake go.exe did not exit within %v", timeout)
}

func hasToolexecBuildFlag(flags []string) bool {
	for _, f := range flags {
		if strings.HasPrefix(f, "-toolexec=") {
			return true
		}
	}
	return false
}

func TestWarmupCancellationCancelsColdWindowsHelperPrep(t *testing.T) {
	realGoBin, err := exec.LookPath("go")
	require.NoError(t, err)

	fakeBinDir := t.TempDir()
	fakeGoExe := buildWarmupFakeGoBinary(t, fakeBinDir)

	// Warm up Windows Defender scan on fakeGo.exe once up front before timing starts.
	warmCmd := exec.Command(fakeGoExe, "version")
	warmCmd.Env = append(os.Environ(), "GORTEX_TEST_REAL_GO="+realGoBin)
	platform.ConfigureBackgroundCommand(warmCmd)
	warmOut, err := warmCmd.CombinedOutput()
	require.NoError(t, err, "fakeGo version warm-up failed:\n%s", string(warmOut))

	origPATH := os.Getenv("PATH")
	t.Setenv("GORTEX_WINDOWS_LOWPRIO_TOOLEXEC", "")
	t.Setenv("GORTEX_TEST_REAL_GO", realGoBin)
	t.Setenv("PATH", fakeBinDir+string(os.PathListSeparator)+origPATH)

	t.Run("preemption_releases_warmup_slot_and_recovers", func(t *testing.T) {
		localAppData := t.TempDir()
		ctrlDir := t.TempDir()
		blockFlagFile := filepath.Join(ctrlDir, "block")
		readyFile := filepath.Join(ctrlDir, "ready")

		t.Setenv("LocalAppData", localAppData)
		t.Setenv("GORTEX_TEST_BLOCK_FILE", blockFlagFile)
		t.Setenv("GORTEX_TEST_READY_FILE", readyFile)
		require.NoError(t, os.WriteFile(blockFlagFile, []byte("1"), 0o600))

		root := typecheckCacheFixture(t)
		p := newTestProvider(t)
		p.warm.quiet = 10 * time.Millisecond
		p.warm.poll = 10 * time.Millisecond
		p.warm.stall = 30 * time.Second

		var (
			hGoMu sync.Mutex
			hGo   windows.Handle
		)
		t.Cleanup(func() {
			_ = p.Close()
			closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			p.waitCheckoutWarmup(closeCtx, root)
			p.waitExportRelists()
			hGoMu.Lock()
			h := hGo
			hGo = 0
			hGoMu.Unlock()
			if h != 0 {
				if status, waitErr := windows.WaitForSingleObject(h, 0); waitErr == nil && status != windows.WAIT_OBJECT_0 {
					_ = windows.TerminateProcess(h, 1)
					_, _ = windows.WaitForSingleObject(h, 5000)
				}
				_ = windows.CloseHandle(h)
			}
		})

		var (
			listingMu     sync.Mutex
			recordedFlags [][]string
		)
		p.packagesLoad = func(cfg *packages.Config, patterns ...string) ([]*packages.Package, error) {
			if warmupListingFlags(cfg) {
				listingMu.Lock()
				recordedFlags = append(recordedFlags, append([]string(nil), cfg.BuildFlags...))
				listingMu.Unlock()
			}
			return packages.Load(cfg, patterns...)
		}

		require.Equal(t, warmupOutcomeStarted, p.WarmCheckoutCompiler(root, cachedScope))

		goPID := waitWarmupReadyGoPID(t, readyFile)
		h := openWarmupTestProcessHandle(goPID)
		hGoMu.Lock()
		hGo = h
		hGoMu.Unlock()

		endLoad := p.beginCompilerLoad(root)
		defer endLoad()

		require.Eventually(t, func() bool {
			p.warm.mu.Lock()
			active := p.warm.active
			p.warm.mu.Unlock()
			return active == nil && warmupStatus(p, root).Preemptions >= 1
		}, 5*time.Second, 10*time.Millisecond, "preemption must release warm-up slot promptly")

		waitWarmupProcessExit(t, h, 5*time.Second)

		listingMu.Lock()
		listingsBeforeResume := len(recordedFlags)
		listingMu.Unlock()
		require.Zero(t, listingsBeforeResume,
			"p.runListing must not run after cancellation during cold helper prep")

		require.NoError(t, os.Remove(blockFlagFile))
		endLoad()

		status := waitWarm(t, p, root)
		require.Equal(t, warmupWarm, status.State)

		listingMu.Lock()
		sawToolexec := false
		for _, flags := range recordedFlags {
			if hasToolexecBuildFlag(flags) {
				sawToolexec = true
				break
			}
		}
		listingMu.Unlock()
		require.True(t, sawToolexec,
			"recovered background listing must include -toolexec= (cold cancel must not poison helper cache)")
	})

	t.Run("stall_deadline_cancels_cold_helper_build_and_escalates", func(t *testing.T) {
		localAppData := t.TempDir()
		ctrlDir := t.TempDir()
		blockFlagFile := filepath.Join(ctrlDir, "block")
		readyFile := filepath.Join(ctrlDir, "ready")

		t.Setenv("LocalAppData", localAppData)
		t.Setenv("GORTEX_TEST_BLOCK_FILE", blockFlagFile)
		t.Setenv("GORTEX_TEST_READY_FILE", readyFile)
		require.NoError(t, os.WriteFile(blockFlagFile, []byte("1"), 0o600))

		root := typecheckCacheFixture(t)
		p := newTestProvider(t)
		p.warm.quiet = 10 * time.Millisecond
		p.warm.poll = 10 * time.Millisecond
		p.warm.stall = 1 * time.Second

		var (
			hGoMu sync.Mutex
			hGo   windows.Handle
		)
		t.Cleanup(func() {
			_ = p.Close()
			closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			p.waitCheckoutWarmup(closeCtx, root)
			p.waitExportRelists()
			hGoMu.Lock()
			h := hGo
			hGo = 0
			hGoMu.Unlock()
			if h != 0 {
				if status, waitErr := windows.WaitForSingleObject(h, 0); waitErr == nil && status != windows.WAIT_OBJECT_0 {
					_ = windows.TerminateProcess(h, 1)
					_, _ = windows.WaitForSingleObject(h, 5000)
				}
				_ = windows.CloseHandle(h)
			}
		})

		var (
			listingMu     sync.Mutex
			recordedFlags [][]string
		)
		p.packagesLoad = func(cfg *packages.Config, patterns ...string) ([]*packages.Package, error) {
			if warmupListingFlags(cfg) {
				listingMu.Lock()
				recordedFlags = append(recordedFlags, append([]string(nil), cfg.BuildFlags...))
				listingMu.Unlock()
			}
			return packages.Load(cfg, patterns...)
		}

		started := time.Now()
		require.Equal(t, warmupOutcomeStarted, p.WarmCheckoutCompiler(root, cachedScope))

		goPID := waitWarmupReadyGoPID(t, readyFile)
		h := openWarmupTestProcessHandle(goPID)
		hGoMu.Lock()
		hGo = h
		hGoMu.Unlock()

		status := waitWarm(t, p, root)
		require.Less(t, time.Since(started), 15*time.Second,
			"stall deadline must cancel cold helper build well below 30s helperBuildTimeout")
		require.Equal(t, warmupWarm, status.State)
		require.GreaterOrEqual(t, status.Escalations, 1)
		waitWarmupProcessExit(t, h, 5*time.Second)

		normal := targetedWarmupBuildFlags()
		listingMu.Lock()
		toolexecListings := 0
		escalatedListings := 0
		for _, flags := range recordedFlags {
			if hasToolexecBuildFlag(flags) {
				toolexecListings++
			}
			if slices.Equal(stripRelistTrailingFlags(flags), normal) {
				escalatedListings++
			}
		}
		listingMu.Unlock()
		require.Zero(t, toolexecListings, "stalled cold helper prep must not start a -toolexec= listing")
		require.GreaterOrEqual(t, escalatedListings, 1, "stalled batch must escalate to targetedWarmupBuildFlags")
	})

	t.Run("relist_stall_deadline_cancels_cold_helper_build_and_escalates", func(t *testing.T) {
		localAppData := t.TempDir()
		ctrlDir := t.TempDir()
		blockFlagFile := filepath.Join(ctrlDir, "block")
		readyFile := filepath.Join(ctrlDir, "ready")

		t.Setenv("LocalAppData", localAppData)
		t.Setenv("GORTEX_TEST_BLOCK_FILE", blockFlagFile)
		t.Setenv("GORTEX_TEST_READY_FILE", readyFile)

		root, leaf, broken := relistChainFixture(t)
		p := newTestProvider(t)
		p.warm.quiet = 10 * time.Millisecond
		p.warm.stall = 1 * time.Second

		var (
			hGoMu sync.Mutex
			hGo   windows.Handle
		)
		t.Cleanup(func() {
			_ = p.Close()
			closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			p.waitCheckoutWarmup(closeCtx, root)
			p.waitExportRelists()
			hGoMu.Lock()
			h := hGo
			hGo = 0
			hGoMu.Unlock()
			if h != 0 {
				if status, waitErr := windows.WaitForSingleObject(h, 0); waitErr == nil && status != windows.WAIT_OBJECT_0 {
					_ = windows.TerminateProcess(h, 1)
					_, _ = windows.WaitForSingleObject(h, 5000)
				}
				_ = windows.CloseHandle(h)
			}
		})

		fixtureStamp := time.Now().Add(-time.Minute)
		writeLeaf := func(content string) {
			t.Helper()
			writeFile(t, root, "leaf/leaf.go", content)
			require.NoError(t, os.Chtimes(filepath.Join(root, "leaf/leaf.go"), fixtureStamp, fixtureStamp))
			fixtureStamp = fixtureStamp.Add(time.Second)
		}
		for _, rel := range []string{"mid/mid.go", "top/top.go"} {
			require.NoError(t, os.Chtimes(filepath.Join(root, rel), fixtureStamp, fixtureStamp))
		}

		writeLeaf(broken)
		retentionPass(t, p, root, relistTopHandle, false, "top while leaf is broken")
		st := retainedState(t, p, root)
		func() {
			st.mu.Lock()
			defer st.mu.Unlock()
			require.Empty(t, st.meta["example.com/relist/leaf"].ExportFile, "fixture: leaf listed without export data")
			require.Empty(t, st.meta["example.com/relist/mid"].ExportFile, "fixture: mid listed without export data")
		}()

		writeLeaf(leaf)
		require.NoError(t, os.WriteFile(blockFlagFile, []byte("1"), 0o600))

		var (
			listingMu     sync.Mutex
			recordedFlags [][]string
		)
		p.packagesLoad = func(cfg *packages.Config, patterns ...string) ([]*packages.Package, error) {
			if warmupListingFlags(cfg) {
				listingMu.Lock()
				recordedFlags = append(recordedFlags, append([]string(nil), cfg.BuildFlags...))
				listingMu.Unlock()
			}
			return packages.Load(cfg, patterns...)
		}

		started := time.Now()
		c := retentionPass(t, p, root, relistTopHandle, true, "edit undone")
		require.Equal(t, 1, c.RelistScheduled)

		goPID := waitWarmupReadyGoPID(t, readyFile)
		h := openWarmupTestProcessHandle(goPID)
		hGoMu.Lock()
		hGo = h
		hGoMu.Unlock()

		waitExportRelistsBounded(t, p, 15*time.Second)
		require.Less(t, time.Since(started), 15*time.Second,
			"relist stall deadline must cancel cold helper build well below 30s helperBuildTimeout")
		waitWarmupProcessExit(t, h, 5*time.Second)

		normal := targetedWarmupBuildFlags()
		listingMu.Lock()
		toolexecListings := 0
		escalatedListings := 0
		for _, flags := range recordedFlags {
			if hasToolexecBuildFlag(flags) {
				toolexecListings++
			}
			if slices.Equal(stripRelistTrailingFlags(flags), normal) {
				escalatedListings++
			}
		}
		listingMu.Unlock()
		require.Zero(t, toolexecListings, "stalled relist helper prep must not start a -toolexec= listing")
		require.GreaterOrEqual(t, escalatedListings, 1, "stalled relist must escalate to targetedWarmupBuildFlags")

		func() {
			st.mu.Lock()
			defer st.mu.Unlock()
			require.False(t, st.relistRunning, "relistRunning must clear after escalated relist finishes")
			require.NotEmpty(t, st.meta["example.com/relist/leaf"].ExportFile, "escalated relist restored leaf export data")
			require.NotEmpty(t, st.meta["example.com/relist/mid"].ExportFile, "escalated relist restored mid export data")
		}()

		c = retentionPass(t, p, root, relistTopHandle, true, "after escalated relist")
		require.Equal(t, 0, c.SourceDependencies, "nothing is checked from source after escalated relist")
		require.Equal(t, 1, c.ClosureHits)
		require.Equal(t, 0, c.ClosureMisses)
		require.Empty(t, c.Bypass)
		require.Equal(t, 0, c.RelistScheduled)
	})
}
