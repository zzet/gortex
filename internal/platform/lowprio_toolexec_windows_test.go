//go:build windows

package platform

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func buildTestHelperBinary(t *testing.T, dir, outName, src string) string {
	t.Helper()
	modDir := filepath.Join(dir, "src-"+strings.TrimSuffix(outName, ".exe"))
	require.NoError(t, os.MkdirAll(modDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(modDir, "go.mod"), []byte("module example.com/helper\n\ngo 1.21\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(modDir, "main.go"), []byte(src), 0o600))
	outExe := filepath.Join(dir, outName)
	cmd := exec.Command("go", "build", "-trimpath", "-buildvcs=false", "-o", outExe, ".")
	cmd.Dir = modDir
	cmd.Env = sanitizedWrapperBuildEnv(runtime.GOARCH)
	ConfigureBackgroundCommand(cmd)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "build %s failed:\n%s", outName, string(out))
	return outExe
}

func fileObjectIdentity(t *testing.T, path string) (vol uint32, idxHigh, idxLow uint32) {
	t.Helper()
	p, err := windows.UTF16PtrFromString(path)
	require.NoError(t, err)
	h, err := windows.CreateFile(p, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	require.NoError(t, err)
	defer func() { _ = windows.CloseHandle(h) }()
	var info windows.ByHandleFileInformation
	require.NoError(t, windows.GetFileInformationByHandle(h, &info))
	return info.VolumeSerialNumber, info.FileIndexHigh, info.FileIndexLow
}

func TestWindowsLowPriorityWrapperSourceVetsAndCrossBuildsAllWindowsArches(t *testing.T) {
	modDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(modDir, "go.mod"), []byte(windowsLowPrioWrapperGoMod), 0o600))
	mainGo := filepath.Join(modDir, "main.go")
	require.NoError(t, os.WriteFile(mainGo, []byte(windowsLowPrioWrapperMainSrc), 0o600))

	fmtCmd := exec.Command("gofmt", "-l", mainGo)
	ConfigureBackgroundCommand(fmtCmd)
	fmtOut, err := fmtCmd.CombinedOutput()
	require.NoError(t, err, "gofmt failed: %s", string(fmtOut))
	require.Empty(t, strings.TrimSpace(string(fmtOut)), "embedded wrapper source is not gofmt-formatted")

	sanitized := sanitizeWrapperBuildEnv([]string{
		`=C:=C:\Temp`,
		"goflags=-mod=vendor",
		"GoToolchain=go1.99.0",
		"GOWORK=/tmp/fake.work",
		"CGO_ENABLED=1",
		"KEEP_ME=ok",
	}, "amd64")
	require.Contains(t, sanitized, `=C:=C:\Temp`)
	require.Contains(t, sanitized, "KEEP_ME=ok")
	require.Contains(t, sanitized, "GOFLAGS=-mod=readonly")
	require.Contains(t, sanitized, "GOTOOLCHAIN=local")
	require.Contains(t, sanitized, "CGO_ENABLED=0")
	for _, entry := range sanitized {
		require.NotEqual(t, "goflags=-mod=vendor", entry)
		require.NotEqual(t, "GoToolchain=go1.99.0", entry)
		require.NotEqual(t, "GOWORK=/tmp/fake.work", entry)
		require.NotEqual(t, "CGO_ENABLED=1", entry)
	}

	outDir := t.TempDir()
	for _, arch := range []string{"amd64", "386", "arm64"} {
		t.Run(arch, func(t *testing.T) {
			env := sanitizedWrapperBuildEnv(arch)

			vetCmd := exec.Command("go", "vet", "./...")
			vetCmd.Dir = modDir
			vetCmd.Env = env
			ConfigureBackgroundCommand(vetCmd)
			vetOut, err := vetCmd.CombinedOutput()
			require.NoError(t, err, "go vet (%s) failed:\n%s", arch, string(vetOut))

			outBin := filepath.Join(outDir, "wrapper_"+arch+".exe")
			buildCmd := exec.Command("go", "build", "-mod=readonly", "-trimpath", "-buildvcs=false", "-ldflags=-s -w", "-o", outBin, ".")
			buildCmd.Dir = modDir
			buildCmd.Env = env
			ConfigureBackgroundCommand(buildCmd)
			buildOut, err := buildCmd.CombinedOutput()
			require.NoError(t, err, "go build (%s) failed:\n%s", arch, string(buildOut))
			info, err := os.Stat(outBin)
			require.NoError(t, err)
			require.Greater(t, info.Size(), int64(0))
		})
	}
}

func TestWindowsLowPriorityToolexecChildPriorityCacheReuseAndCorruptRecovery(t *testing.T) {
	cacheDir := filepath.Join(t.TempDir(), "dir with 'spaces' and quotes")
	exePath, quoted := ensureWindowsLowPriorityToolexec(t.Context(), cacheDir)
	require.NotEmpty(t, exePath)
	require.NotEmpty(t, quoted)
	require.Equal(t, exePath, unquoteGoToolexecArg(quoted))
	require.True(t, strings.HasPrefix(quoted, `"`), "spaced/quoted path must be quoted: %q", quoted)

	binDir := t.TempDir()
	childProbeExe := buildTestHelperBinary(t, binDir, "childprobe.exe", `package main

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"syscall"
)

var (
	kernel32             = syscall.NewLazyDLL("kernel32.dll")
	procGetPriorityClass = kernel32.NewProc("GetPriorityClass")
)

func main() {
	exitCode := 0
	if len(os.Args) > 1 {
		if n, err := strconv.Atoi(os.Args[1]); err == nil {
			exitCode = n
		}
	}
	in, _ := io.ReadAll(os.Stdin)
	cur, _ := syscall.GetCurrentProcess()
	prio, _, _ := procGetPriorityClass.Call(uintptr(cur))
	fmt.Printf("PRIO=0x%x\nIN=%s", prio, string(in))
	fmt.Fprint(os.Stderr, "ERR=child-stderr-bytes")
	os.Exit(exitCode)
}
`)

	callerExe := buildTestHelperBinary(t, binDir, "caller.exe", `package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

var (
	kernel32             = syscall.NewLazyDLL("kernel32.dll")
	procGetPriorityClass = kernel32.NewProc("GetPriorityClass")
)

func main() {
	cmd := exec.Command(os.Args[1], os.Args[2:]...)
	cmd.Stdin = bytes.NewBufferString("hello-stdin-payload")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(99)
		}
	}
	cur, _ := syscall.GetCurrentProcess()
	prio, _, _ := procGetPriorityClass.Call(uintptr(cur))
	fmt.Printf("CALLER_PRIO=0x%x\nCHILD_EXIT=%d\nCHILD_STDOUT=%q\nCHILD_STDERR=%q\n", prio, exitCode, stdout.String(), stderr.String())
}
`)

	runCaller := func(exitCode int) string {
		t.Helper()
		cmd := exec.Command(callerExe, exePath, childProbeExe, strconv.Itoa(exitCode))
		cmd.SysProcAttr = &syscall.SysProcAttr{
			HideWindow:    true,
			CreationFlags: windows.NORMAL_PRIORITY_CLASS | windows.CREATE_NO_WINDOW,
		}
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "caller.exe failed:\n%s", string(out))
		return string(out)
	}

	for _, wantExit := range []int{0, 17} {
		out := runCaller(wantExit)
		require.Contains(t, out, fmt.Sprintf("CALLER_PRIO=0x%x\n", windows.NORMAL_PRIORITY_CLASS),
			"non-go.exe caller priority must stay NORMAL: %s", out)
		require.Contains(t, out, fmt.Sprintf("CHILD_EXIT=%d\n", wantExit), out)
		wantChildStdout := fmt.Sprintf("PRIO=0x%x\nIN=hello-stdin-payload", windows.IDLE_PRIORITY_CLASS)
		require.Contains(t, out, fmt.Sprintf("CHILD_STDOUT=%q\n", wantChildStdout), out)
		require.Contains(t, out, fmt.Sprintf("CHILD_STDERR=%q\n", "ERR=child-stderr-bytes"), out)
	}

	vol1, hi1, lo1 := fileObjectIdentity(t, exePath)
	exePath2, quoted2 := ensureWindowsLowPriorityToolexec(t.Context(), cacheDir)
	require.Equal(t, exePath, exePath2)
	require.Equal(t, quoted, quoted2)
	vol2, hi2, lo2 := fileObjectIdentity(t, exePath2)
	require.Equal(t, [3]uint32{vol1, hi1, lo1}, [3]uint32{vol2, hi2, lo2},
		"second ensureWindowsLowPriorityToolexec call must reuse existing file without rebuilding")

	// Overwrite the cached helper with corrupt bytes and verify that
	// ensureWindowsLowPriorityToolexec replaces it atomically once the staged
	// rebuild passes --probe (without deleting exePath before rebuild).
	require.NoError(t, os.WriteFile(exePath, []byte("corrupt-not-a-pe-binary"), 0o600))
	require.False(t, probeLowPriorityToolexec(t.Context(), exePath))
	rebuiltPath, rebuiltQuoted := ensureWindowsLowPriorityToolexec(t.Context(), cacheDir)
	require.Equal(t, exePath, rebuiltPath)
	require.Equal(t, quoted, rebuiltQuoted)
	require.True(t, probeLowPriorityToolexec(t.Context(), rebuiltPath))
}

func TestWindowsLowPriorityToolexecPreservesCachedHelperStillInUse(t *testing.T) {
	cacheDir := t.TempDir()
	t.Cleanup(func() {
		windowsLowPrioMu.Lock()
		delete(windowsLowPrioByDir, cacheDir)
		windowsLowPrioMu.Unlock()
	})

	exePath, quoted := ensureWindowsLowPriorityToolexec(t.Context(), cacheDir)
	require.NotEmpty(t, exePath)
	require.NotEmpty(t, quoted)

	helperBytes, err := os.ReadFile(exePath)
	require.NoError(t, err)
	olderSibling := filepath.Join(cacheDir, toolexecBinaryPrefix+"00000000deadbeef"+toolexecBinarySuffix)
	require.NotEqual(t, filepath.Base(exePath), filepath.Base(olderSibling))
	require.NoError(t, os.WriteFile(olderSibling, helperBytes, 0o700))

	require.True(t, probeLowPriorityToolexec(t.Context(), olderSibling))
	oldVol, oldHi, oldLo := fileObjectIdentity(t, olderSibling)

	oldTime := time.Now().Add(-30 * 24 * time.Hour)
	require.NoError(t, os.Chtimes(olderSibling, oldTime, oldTime))

	olderQuoted := QuoteGoToolexecArg(olderSibling)
	require.NotEmpty(t, olderQuoted)
	windowsLowPrioMu.Lock()
	windowsLowPrioByDir[cacheDir] = cachedToolexecEntry{
		exePath: olderSibling,
		quoted:  olderQuoted,
	}
	windowsLowPrioMu.Unlock()

	require.Equal(t, olderQuoted, cachedWindowsLowPriorityToolexec(t.Context(), cacheDir))
	infoBefore, err := os.Stat(olderSibling)
	require.NoError(t, err)
	require.Greater(t, time.Since(infoBefore.ModTime()), 29*24*time.Hour)

	// Newer daemon warm disk-cache hit in the same cacheDir.
	gotExe1, gotQuoted1 := ensureWindowsLowPriorityToolexec(t.Context(), cacheDir)
	require.Equal(t, exePath, gotExe1)
	require.Equal(t, quoted, gotQuoted1)

	// Newer daemon cold build + atomic publish in the same cacheDir.
	require.NoError(t, os.Remove(exePath))
	gotExe2, gotQuoted2 := ensureWindowsLowPriorityToolexec(t.Context(), cacheDir)
	require.Equal(t, exePath, gotExe2)
	require.Equal(t, quoted, gotQuoted2)
	require.True(t, probeLowPriorityToolexec(t.Context(), gotExe2))

	// Older daemon's aged cached helper must remain intact and functional.
	require.Equal(t, olderQuoted, cachedWindowsLowPriorityToolexec(t.Context(), cacheDir))
	curVol, curHi, curLo := fileObjectIdentity(t, olderSibling)
	require.Equal(t, [3]uint32{oldVol, oldHi, oldLo}, [3]uint32{curVol, curHi, curLo},
		"aged cached helper still in use by an older daemon must not be deleted or overwritten")
	infoAfter, err := os.Stat(olderSibling)
	require.NoError(t, err)
	require.Greater(t, time.Since(infoAfter.ModTime()), 29*24*time.Hour)
	require.True(t, probeLowPriorityToolexec(t.Context(), olderSibling))

	goBin, err := exec.LookPath("go")
	require.NoError(t, err)
	cmd := exec.Command(olderSibling, goBin, "version")
	ConfigureBackgroundCommand(cmd)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "aged cached helper failed to wrap go version:\n%s", string(out))
	require.True(t, strings.HasPrefix(strings.TrimSpace(string(out)), "go version"),
		"unexpected wrapped go version output: %q", string(out))
}

func TestWindowsLowPriorityToolexecFollowsLocalAppDataAndRecoversDeletedBinary(t *testing.T) {
	t.Setenv("GORTEX_WINDOWS_LOWPRIO_TOOLEXEC", "")

	dir1 := t.TempDir()
	t.Setenv("LocalAppData", dir1)
	quoted1 := LowPriorityToolexec(t.Context())
	require.NotEmpty(t, quoted1)
	exe1 := unquoteGoToolexecArg(quoted1)
	require.True(t, strings.HasPrefix(strings.ToLower(filepath.Clean(exe1)), strings.ToLower(filepath.Clean(dir1))),
		"expected %q inside %q", exe1, dir1)
	require.True(t, probeLowPriorityToolexec(t.Context(), exe1))

	require.NoError(t, os.RemoveAll(dir1))

	dir2 := t.TempDir()
	t.Setenv("LocalAppData", dir2)
	quoted2 := LowPriorityToolexec(t.Context())
	require.NotEmpty(t, quoted2)
	exe2 := unquoteGoToolexecArg(quoted2)
	require.True(t, strings.HasPrefix(strings.ToLower(filepath.Clean(exe2)), strings.ToLower(filepath.Clean(dir2))),
		"expected %q inside %q", exe2, dir2)
	require.True(t, probeLowPriorityToolexec(t.Context(), exe2))

	require.NoError(t, os.Remove(exe2))
	_, err := os.Stat(exe2)
	require.True(t, os.IsNotExist(err))

	quoted3 := LowPriorityToolexec(t.Context())
	require.Equal(t, quoted2, quoted3)
	exe3 := unquoteGoToolexecArg(quoted3)
	require.True(t, probeLowPriorityToolexec(t.Context(), exe3))
}

// TestWindowsLowPriorityToolexecLowersParentGoAndKillsWrappedSubtreeOnParentExit
// verifies the Windows -toolexec wrapper's parent-go.exe lifecycle contract:
// lowering a verified parent go.exe to IDLE_PRIORITY_CLASS (so subsequent
// direct children of go.exe inherit idle priority) and scoping parent-exit
// Job Object termination strictly to the wrapped tool and its descendants
// (matching assignKillOnCloseJob's boundary; direct non-toolexec children of
// go.exe live outside the wrapper's Job Object).
func TestWindowsLowPriorityToolexecLowersParentGoAndKillsWrappedSubtreeOnParentExit(t *testing.T) {
	cacheDir := t.TempDir()
	exePath, _ := ensureWindowsLowPriorityToolexec(t.Context(), cacheDir)
	require.NotEmpty(t, exePath)

	binDir := t.TempDir()
	toolExe := buildTestHelperBinary(t, binDir, "toolhelper.exe", `package main

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
)

var (
	kernel32             = syscall.NewLazyDLL("kernel32.dll")
	procGetPriorityClass = kernel32.NewProc("GetPriorityClass")
)

func main() {
	if len(os.Args) < 2 {
		os.Exit(2)
	}
	switch os.Args[1] {
	case "noop":
		os.Exit(0)
	case "print-prio":
		cur, _ := syscall.GetCurrentProcess()
		prio, _, _ := procGetPriorityClass.Call(uintptr(cur))
		fmt.Printf("0x%x\n", prio)
	case "sleep-grandchild":
		time.Sleep(60 * time.Second)
	case "sleep-child":
		gc := exec.Command(os.Args[0], "sleep-grandchild")
		gc.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
		if err := gc.Start(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(3)
		}
		fmt.Printf("%d %d\n", os.Getpid(), gc.Process.Pid)
		_ = os.Stdout.Close()
		time.Sleep(60 * time.Second)
	case "marker":
		_ = os.WriteFile(os.Args[2], []byte("ran"), 0o600)
		os.Exit(0)
	default:
		os.Exit(4)
	}
}
`)

	fakeGoExe := buildTestHelperBinary(t, binDir, "go.exe", `package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"unsafe"
)

var (
	kernel32             = syscall.NewLazyDLL("kernel32.dll")
	procGetPriorityClass = kernel32.NewProc("GetPriorityClass")
)

func main() {
	if len(os.Args) < 3 {
		os.Exit(2)
	}
	mode := os.Args[1]
	wrapper := os.Args[2]
	switch mode {
	case "priority":
		if len(os.Args) < 4 {
			os.Exit(2)
		}
		cmd := exec.Command(wrapper, os.Args[3:]...)
		if err := cmd.Run(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(3)
		}
		cur, _ := syscall.GetCurrentProcess()
		prio, _, _ := procGetPriorityClass.Call(uintptr(cur))
		directCmd := exec.Command(os.Args[3], "print-prio")
		directCmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
		directOut, err := directCmd.CombinedOutput()
		if err != nil {
			fmt.Fprintf(os.Stderr, "direct child failed: %v\n%s\n", err, string(directOut))
			os.Exit(3)
		}
		fmt.Printf("PARENT_PRIO=0x%x\nDIRECT_CHILD_PRIO=%s\n", prio, strings.TrimSpace(string(directOut)))
	case "preempt":
		r, w, err := os.Pipe()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(3)
		}
		cmd := exec.Command(wrapper, os.Args[3:]...)
		cmd.Stdout = w
		if err := cmd.Start(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(3)
		}
		_ = w.Close()
		line, err := bufio.NewReader(r).ReadString('\n')
		_ = r.Close()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(3)
		}
		fmt.Print(line)
		os.Exit(0)
	case "preStartDeadUnreapedParent":
		// Spawn wrapper suspended so the outer test can observe it starting
		// after fake go.exe has terminated while its EPROCESS handle stays open.
		var parts []string
		parts = append(parts, syscall.EscapeArg(wrapper))
		for _, a := range os.Args[3:] {
			parts = append(parts, syscall.EscapeArg(a))
		}
		cmdLine, err := syscall.UTF16PtrFromString(strings.Join(parts, " "))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(3)
		}
		appName, err := syscall.UTF16PtrFromString(wrapper)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(3)
		}
		var si syscall.StartupInfo
		si.Cb = uint32(unsafe.Sizeof(si))
		var pi syscall.ProcessInformation
		const createSuspended = 0x00000004
		const createNoWindow = 0x08000000
		if err := syscall.CreateProcess(appName, cmdLine, nil, nil, false, createSuspended|createNoWindow, nil, nil, &si, &pi); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(3)
		}
		_ = syscall.CloseHandle(pi.Process)
		_ = syscall.CloseHandle(pi.Thread)
		fmt.Printf("%d %d\n", pi.ProcessId, pi.ThreadId)
		// Wait for the outer test to grab handles before exiting.
		_, _ = io.ReadAll(os.Stdin)
		os.Exit(0)
	default:
		os.Exit(4)
	}
}
`)

	t.Run("priority", func(t *testing.T) {
		cmd := exec.Command(fakeGoExe, "priority", exePath, toolExe, "noop")
		cmd.SysProcAttr = &syscall.SysProcAttr{
			HideWindow:    true,
			CreationFlags: windows.NORMAL_PRIORITY_CLASS | windows.CREATE_NO_WINDOW,
		}
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "fake go.exe priority mode failed:\n%s", string(out))
		require.Equal(t,
			fmt.Sprintf("PARENT_PRIO=0x%x\nDIRECT_CHILD_PRIO=0x%x", windows.IDLE_PRIORITY_CLASS, windows.IDLE_PRIORITY_CLASS),
			strings.TrimSpace(string(out)),
			"wrapper must lower verified parent go.exe to IDLE_PRIORITY_CLASS so subsequent direct children inherit idle priority")
	})

	t.Run("preempt", func(t *testing.T) {
		cmd := exec.Command(fakeGoExe, "preempt", exePath, toolExe, "sleep-child")
		cmd.SysProcAttr = &syscall.SysProcAttr{
			HideWindow:    true,
			CreationFlags: windows.NORMAL_PRIORITY_CLASS | windows.CREATE_NO_WINDOW,
		}
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "fake go.exe preempt mode failed:\n%s", string(out))
		fields := strings.Fields(strings.TrimSpace(string(out)))
		require.Len(t, fields, 2, "expected child and grandchild PIDs, got %q", string(out))
		childPID, err := strconv.Atoi(fields[0])
		require.NoError(t, err)
		grandchildPID, err := strconv.Atoi(fields[1])
		require.NoError(t, err)

		for _, tc := range []struct {
			name string
			pid  int
		}{
			{name: "child", pid: childPID},
			{name: "grandchild", pid: grandchildPID},
		} {
			h, openErr := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(tc.pid))
			if openErr != nil {
				// Process already exited and was reaped.
				continue
			}
			waitStatus, waitErr := windows.WaitForSingleObject(h, 5000)
			_ = windows.CloseHandle(h)
			require.NoError(t, waitErr)
			require.Equal(t, uint32(windows.WAIT_OBJECT_0), waitStatus,
				"%s pid %d did not exit within 5s after parent go.exe exited", tc.name, tc.pid)
		}
	})

	t.Run("preStartDeadUnreapedParent", func(t *testing.T) {
		markerFile := filepath.Join(t.TempDir(), "should-not-exist.txt")
		cmd := exec.Command(fakeGoExe, "preStartDeadUnreapedParent", exePath, toolExe, "marker", markerFile)
		cmd.SysProcAttr = &syscall.SysProcAttr{
			HideWindow:    true,
			CreationFlags: windows.NORMAL_PRIORITY_CLASS | windows.CREATE_NO_WINDOW,
		}
		stdinPipe, err := cmd.StdinPipe()
		require.NoError(t, err)
		stdoutPipe, err := cmd.StdoutPipe()
		require.NoError(t, err)
		var stderrBuf bytes.Buffer
		cmd.Stderr = &stderrBuf
		require.NoError(t, cmd.Start())
		defer func() {
			_ = stdinPipe.Close()
			_ = cmd.Wait()
		}()

		// Hold an open handle to fake go.exe so its EPROCESS stays
		// terminated-but-unreaped when the suspended wrapper resumes.
		hFakeGo, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(cmd.Process.Pid))
		require.NoError(t, err)
		defer func() { _ = windows.CloseHandle(hFakeGo) }()

		line, err := bufio.NewReader(stdoutPipe).ReadString('\n')
		require.NoError(t, err, "stderr: %s", stderrBuf.String())
		fields := strings.Fields(strings.TrimSpace(line))
		require.Len(t, fields, 2, "expected wrapper PID and TID, got %q", line)
		wrapperPID, err := strconv.Atoi(fields[0])
		require.NoError(t, err)
		wrapperTID, err := strconv.Atoi(fields[1])
		require.NoError(t, err)

		hWrapperProc, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(wrapperPID))
		require.NoError(t, err)
		defer func() { _ = windows.CloseHandle(hWrapperProc) }()

		hWrapperThread, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, uint32(wrapperTID))
		require.NoError(t, err)
		defer func() { _ = windows.CloseHandle(hWrapperThread) }()

		// Release fake go.exe to exit while hFakeGo keeps its EPROCESS alive.
		require.NoError(t, stdinPipe.Close())
		waitStatus, err := windows.WaitForSingleObject(hFakeGo, 5000)
		require.NoError(t, err)
		require.Equal(t, uint32(windows.WAIT_OBJECT_0), waitStatus)

		_, err = windows.ResumeThread(hWrapperThread)
		require.NoError(t, err)

		waitStatus, err = windows.WaitForSingleObject(hWrapperProc, 5000)
		require.NoError(t, err)
		require.Equal(t, uint32(windows.WAIT_OBJECT_0), waitStatus)

		var exitCode uint32
		require.NoError(t, windows.GetExitCodeProcess(hWrapperProc, &exitCode))
		require.Equal(t, uint32(1), exitCode, "wrapper must exit with code 1 when parent go.exe already died")

		_, statErr := os.Stat(markerFile)
		require.True(t, os.IsNotExist(statErr), "child tool must never start after parent go.exe already died")
	})
}

func TestWindowsLowPriorityToolexecWorksWithSpacedPathInGoList(t *testing.T) {
	cacheDir := filepath.Join(t.TempDir(), "cache dir with spaces")
	exePath, quoted := ensureWindowsLowPriorityToolexec(t.Context(), cacheDir)
	require.NotEmpty(t, exePath)
	require.NotEmpty(t, quoted)
	require.True(t, strings.HasPrefix(quoted, `"`))

	modDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(modDir, "go.mod"), []byte("module example.com/spacedlist\n\ngo 1.21\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(modDir, "pkg.go"), []byte("package spacedlist\n\nfunc Value() int { return 42 }\n"), 0o600))

	goCache := t.TempDir()
	runList := func(extraFlags ...string) (string, []byte) {
		t.Helper()
		args := append([]string{"list", "-export", "-trimpath"}, extraFlags...)
		args = append(args, "-f", "{{.Export}}", "./...")
		cmd := exec.Command("go", args...)
		cmd.Dir = modDir
		cmd.Env = append(os.Environ(), "GOCACHE="+goCache, "GOWORK=off")
		ConfigureBackgroundCommand(cmd)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "go %v failed:\n%s", args, string(out))
		exportPath := strings.TrimSpace(string(out))
		require.NotEmpty(t, exportPath)
		data, err := os.ReadFile(exportPath)
		require.NoError(t, err)
		return exportPath, data
	}

	wrappedPath, wrappedBytes := runList("-toolexec=" + quoted)
	plainPath, plainBytes := runList()
	require.Equal(t, plainPath, wrappedPath, "toolexec wrapper must produce identical GOCACHE ExportFile path")
	require.Equal(t, plainBytes, wrappedBytes, "toolexec wrapper must produce byte-for-byte identical ExportFile")
}

func openTestProcessHandle(pid int) windows.Handle {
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

func waitTestProcessExit(t *testing.T, h windows.Handle, timeout time.Duration, label string) {
	t.Helper()
	if h == 0 {
		return
	}
	status, err := windows.WaitForSingleObject(h, uint32(timeout.Milliseconds()))
	require.NoError(t, err, "WaitForSingleObject(%s)", label)
	require.Equal(t, uint32(windows.WAIT_OBJECT_0), status, "%s did not exit within %v", label, timeout)
}

func cleanupTestProcessHandles(handles []windows.Handle) {
	for _, h := range handles {
		if h == 0 {
			continue
		}
		if status, err := windows.WaitForSingleObject(h, 0); err == nil && status != windows.WAIT_OBJECT_0 {
			_ = windows.TerminateProcess(h, 1)
			_, _ = windows.WaitForSingleObject(h, 5000)
		}
		_ = windows.CloseHandle(h)
	}
}

func waitAndParseReadyFile(t *testing.T, path string) map[string]string {
	t.Helper()
	var raw []byte
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(path)
		if err != nil {
			return false
		}
		raw = data
		return true
	}, 15*time.Second, 10*time.Millisecond, "timed out waiting for ready file %s", path)
	out := make(map[string]string)
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		line = strings.TrimRight(line, "\r")
		if k, v, ok := strings.Cut(line, "="); ok {
			out[k] = v
		}
	}
	return out
}

func TestWindowsLowPriorityToolexecColdPrepareCancellationAndBuildFlags(t *testing.T) {
	realGoBin, err := exec.LookPath("go")
	require.NoError(t, err)

	fakeBinDir := t.TempDir()
	fakeGoExe := buildTestHelperBinary(t, fakeBinDir, "go.exe", `package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

var (
	kernel32             = syscall.NewLazyDLL("kernel32.dll")
	procGetPriorityClass = kernel32.NewProc("GetPriorityClass")
)

func writeAtomic(path, content string) error {
	tmp := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func main() {
	if len(os.Args) >= 2 && os.Args[1] == "__sleep_child__" {
		time.Sleep(60 * time.Second)
		return
	}
	blockFile := os.Getenv("GORTEX_TEST_BLOCK_FILE")
	if len(os.Args) >= 2 && os.Args[1] == "build" && blockFile != "" {
		if _, err := os.Stat(blockFile); err == nil {
			cur, _ := syscall.GetCurrentProcess()
			prio, _, _ := procGetPriorityClass.Call(uintptr(cur))
			child := exec.Command(os.Args[0], "__sleep_child__")
			child.SysProcAttr = &syscall.SysProcAttr{
				HideWindow:    true,
				CreationFlags: 0x08000000,
			}
			if err := child.Start(); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(3)
			}
			readyFile := os.Getenv("GORTEX_TEST_READY_FILE")
			if readyFile != "" {
				payload := fmt.Sprintf(
					"PRIO=0x%x\nARGS=%s\nGO_PID=%d\nCHILD_PID=%d\n",
					prio,
					strings.Join(os.Args[1:], "\x1f"),
					os.Getpid(),
					child.Process.Pid,
				)
				if err := writeAtomic(readyFile, payload); err != nil {
					_ = child.Process.Kill()
					fmt.Fprintln(os.Stderr, err)
					os.Exit(4)
				}
			}
			time.Sleep(60 * time.Second)
			_ = child.Process.Kill()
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
`)

	probeDir := t.TempDir()
	probeSleeperExe := buildTestHelperBinary(t, probeDir, "probe-sleeper.exe", `package main

import (
	"fmt"
	"os"
	"syscall"
	"time"
)

var (
	kernel32             = syscall.NewLazyDLL("kernel32.dll")
	procGetPriorityClass = kernel32.NewProc("GetPriorityClass")
)

func writeAtomic(path, content string) error {
	tmp := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func main() {
	if len(os.Args) != 2 || os.Args[1] != "--probe" {
		os.Exit(2)
	}
	cur, _ := syscall.GetCurrentProcess()
	prio, _, _ := procGetPriorityClass.Call(uintptr(cur))
	readyFile := os.Getenv("GORTEX_TEST_PROBE_READY_FILE")
	if readyFile != "" {
		payload := fmt.Sprintf("PROBE_PID=%d\nPROBE_PRIO=0x%x\n", os.Getpid(), prio)
		if err := writeAtomic(readyFile, payload); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(3)
		}
	}
	time.Sleep(60 * time.Second)
}
`)

	// Warm up Windows Defender scan on fakeGo.exe and probeSleeper.exe once up
	// front before PATH redirection and timed assertions start.
	warmCmd := exec.Command(fakeGoExe, "version")
	warmCmd.Env = append(os.Environ(), "GORTEX_TEST_REAL_GO="+realGoBin)
	ConfigureBackgroundCommand(warmCmd)
	warmOut, err := warmCmd.CombinedOutput()
	require.NoError(t, err, "fakeGo version warm-up failed:\n%s", string(warmOut))

	probeWarmCmd := exec.Command(probeSleeperExe)
	ConfigureBackgroundCommand(probeWarmCmd)
	_ = probeWarmCmd.Run()

	origPATH := os.Getenv("PATH")
	t.Setenv("GORTEX_WINDOWS_LOWPRIO_TOOLEXEC", "")
	t.Setenv("GORTEX_TEST_REAL_GO", realGoBin)
	t.Setenv("PATH", fakeBinDir+string(os.PathListSeparator)+origPATH)

	t.Run("cancel_during_cold_build_and_recover", func(t *testing.T) {
		localAppData := t.TempDir()
		cacheDir := filepath.Clean(filepath.Join(localAppData, "gortex", "toolexec"))
		ctrlDir := t.TempDir()
		blockFlagFile := filepath.Join(ctrlDir, "block")
		readyFile := filepath.Join(ctrlDir, "ready")

		t.Setenv("LocalAppData", localAppData)
		t.Setenv("GORTEX_TEST_BLOCK_FILE", blockFlagFile)
		t.Setenv("GORTEX_TEST_READY_FILE", readyFile)
		require.NoError(t, os.WriteFile(blockFlagFile, []byte("1"), 0o600))

		ctx, cancel := context.WithCancel(t.Context())
		resCh := make(chan string, 1)
		var (
			wg        sync.WaitGroup
			handlesMu sync.Mutex
			handles   []windows.Handle
		)
		t.Cleanup(func() {
			cancel()
			wg.Wait()
			handlesMu.Lock()
			toClose := append([]windows.Handle(nil), handles...)
			handles = nil
			handlesMu.Unlock()
			cleanupTestProcessHandles(toClose)
			windowsLowPrioMu.Lock()
			_, stillInFlight := windowsLowPrioInFlight[cacheDir]
			delete(windowsLowPrioByDir, cacheDir)
			windowsLowPrioMu.Unlock()
			require.False(t, stillInFlight, "windowsLowPrioInFlight must be empty for %s", cacheDir)
		})

		wg.Add(1)
		go func() {
			defer wg.Done()
			resCh <- LowPriorityToolexec(ctx)
		}()

		kv := waitAndParseReadyFile(t, readyFile)
		goPID, err := strconv.Atoi(kv["GO_PID"])
		require.NoError(t, err, "GO_PID=%q", kv["GO_PID"])
		childPID, err := strconv.Atoi(kv["CHILD_PID"])
		require.NoError(t, err, "CHILD_PID=%q", kv["CHILD_PID"])

		hGo := openTestProcessHandle(goPID)
		hChild := openTestProcessHandle(childPID)
		handlesMu.Lock()
		handles = append(handles, hGo, hChild)
		handlesMu.Unlock()

		require.Equal(t, fmt.Sprintf("0x%x", windows.IDLE_PRIORITY_CLASS), kv["PRIO"],
			"cold helper go build must run at IDLE_PRIORITY_CLASS")
		args := strings.Split(kv["ARGS"], "\x1f")
		require.Contains(t, args, "-p="+strconv.Itoa(helperBuildParallelism()),
			"cold helper go build must cap parallelism: %v", args)

		cancel()

		select {
		case got := <-resCh:
			require.Empty(t, got, "canceled cold helper build must return empty string")
		case <-time.After(5 * time.Second):
			t.Fatal("LowPriorityToolexec did not return promptly after context cancel")
		}

		waitTestProcessExit(t, hGo, 5*time.Second, "go.exe")
		waitTestProcessExit(t, hChild, 5*time.Second, "child sleeper")

		entries, err := os.ReadDir(cacheDir)
		require.NoError(t, err)
		for _, entry := range entries {
			require.False(t, strings.HasPrefix(entry.Name(), "build-"),
				"leftover build temp dir after cancel: %q", entry.Name())
		}

		require.NoError(t, os.Remove(blockFlagFile))
		got := LowPriorityToolexec(t.Context())
		require.NotEmpty(t, got, "caller cancellation must not poison retryAfter cooldown")
		require.True(t, probeLowPriorityToolexec(t.Context(), unquoteGoToolexecArg(got)))
	})

	t.Run("concurrent_waiter_cancels_while_cold_build_runs", func(t *testing.T) {
		localAppData := t.TempDir()
		cacheDir := filepath.Clean(filepath.Join(localAppData, "gortex", "toolexec"))
		ctrlDir := t.TempDir()
		blockFlagFile := filepath.Join(ctrlDir, "block")
		readyFile := filepath.Join(ctrlDir, "ready")

		t.Setenv("LocalAppData", localAppData)
		t.Setenv("GORTEX_TEST_BLOCK_FILE", blockFlagFile)
		t.Setenv("GORTEX_TEST_READY_FILE", readyFile)
		require.NoError(t, os.WriteFile(blockFlagFile, []byte("1"), 0o600))

		ctxA, cancelA := context.WithCancel(t.Context())
		ctxB, cancelB := context.WithCancel(t.Context())
		resChA := make(chan string, 1)
		resChB := make(chan string, 1)
		var (
			wg        sync.WaitGroup
			handlesMu sync.Mutex
			handles   []windows.Handle
		)
		t.Cleanup(func() {
			cancelB()
			cancelA()
			wg.Wait()
			handlesMu.Lock()
			toClose := append([]windows.Handle(nil), handles...)
			handles = nil
			handlesMu.Unlock()
			cleanupTestProcessHandles(toClose)
			windowsLowPrioMu.Lock()
			_, stillInFlight := windowsLowPrioInFlight[cacheDir]
			delete(windowsLowPrioByDir, cacheDir)
			windowsLowPrioMu.Unlock()
			require.False(t, stillInFlight, "windowsLowPrioInFlight must be empty for %s", cacheDir)
		})

		wg.Add(1)
		go func() {
			defer wg.Done()
			resChA <- LowPriorityToolexec(ctxA)
		}()

		kv := waitAndParseReadyFile(t, readyFile)
		goPID, err := strconv.Atoi(kv["GO_PID"])
		require.NoError(t, err, "GO_PID=%q", kv["GO_PID"])
		childPID, err := strconv.Atoi(kv["CHILD_PID"])
		require.NoError(t, err, "CHILD_PID=%q", kv["CHILD_PID"])

		hGo := openTestProcessHandle(goPID)
		hChild := openTestProcessHandle(childPID)
		handlesMu.Lock()
		handles = append(handles, hGo, hChild)
		handlesMu.Unlock()
		require.NotEqual(t, windows.Handle(0), hGo, "go.exe should still be running")

		wg.Add(1)
		go func() {
			defer wg.Done()
			resChB <- LowPriorityToolexec(ctxB)
		}()

		time.Sleep(50 * time.Millisecond)
		cancelB()

		select {
		case gotB := <-resChB:
			require.Empty(t, gotB, "canceled waiter must return empty string")
		case <-time.After(2 * time.Second):
			t.Fatal("waiter B did not unblock promptly on ctxB cancel")
		}

		select {
		case gotA := <-resChA:
			t.Fatalf("caller A returned unexpectedly when waiter B canceled: %q", gotA)
		default:
		}

		status, waitErr := windows.WaitForSingleObject(hGo, 0)
		require.NoError(t, waitErr)
		require.Equal(t, uint32(windows.WAIT_TIMEOUT), status,
			"go.exe must remain running when only waiter B cancels")

		cancelA()

		select {
		case gotA := <-resChA:
			require.Empty(t, gotA, "canceled caller A must return empty string")
		case <-time.After(5 * time.Second):
			t.Fatal("caller A did not return promptly after ctxA cancel")
		}

		waitTestProcessExit(t, hGo, 5*time.Second, "go.exe")
		waitTestProcessExit(t, hChild, 5*time.Second, "child sleeper")
	})

	t.Run("pre_canceled_context_does_not_invoke_go_build", func(t *testing.T) {
		localAppData := t.TempDir()
		cacheDir := filepath.Clean(filepath.Join(localAppData, "gortex", "toolexec"))
		ctrlDir := t.TempDir()
		blockFlagFile := filepath.Join(ctrlDir, "block")
		readyFile := filepath.Join(ctrlDir, "ready")

		t.Setenv("LocalAppData", localAppData)
		t.Setenv("GORTEX_TEST_BLOCK_FILE", blockFlagFile)
		t.Setenv("GORTEX_TEST_READY_FILE", readyFile)
		require.NoError(t, os.WriteFile(blockFlagFile, []byte("1"), 0o600))

		t.Cleanup(func() {
			windowsLowPrioMu.Lock()
			_, stillInFlight := windowsLowPrioInFlight[cacheDir]
			delete(windowsLowPrioByDir, cacheDir)
			windowsLowPrioMu.Unlock()
			require.False(t, stillInFlight, "windowsLowPrioInFlight must be empty for %s", cacheDir)
		})

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		require.Empty(t, LowPriorityToolexec(ctx))
		_, statErr := os.Stat(readyFile)
		require.True(t, os.IsNotExist(statErr), "pre-canceled context must not invoke go build")
	})

	t.Run("cancel_during_cold_probe", func(t *testing.T) {
		cacheDir := filepath.Clean(t.TempDir())
		ctrlDir := t.TempDir()
		blockFlagFile := filepath.Join(ctrlDir, "block")
		buildReadyFile := filepath.Join(ctrlDir, "build-ready")
		probeReadyFile := filepath.Join(ctrlDir, "probe-ready")

		t.Setenv("GORTEX_TEST_BLOCK_FILE", blockFlagFile)
		t.Setenv("GORTEX_TEST_READY_FILE", buildReadyFile)
		t.Setenv("GORTEX_TEST_PROBE_READY_FILE", probeReadyFile)

		probeBytes, err := os.ReadFile(probeSleeperExe)
		require.NoError(t, err)
		targetExe := windowsLowPriorityToolexecPath(cacheDir)
		require.NoError(t, os.WriteFile(targetExe, probeBytes, 0o700))
		require.NoError(t, os.WriteFile(blockFlagFile, []byte("1"), 0o600))

		ctx, cancel := context.WithCancel(t.Context())
		type ensureRes struct {
			exePath string
			quoted  string
		}
		resCh := make(chan ensureRes, 1)
		var (
			wg        sync.WaitGroup
			handlesMu sync.Mutex
			handles   []windows.Handle
		)
		t.Cleanup(func() {
			cancel()
			wg.Wait()
			handlesMu.Lock()
			toClose := append([]windows.Handle(nil), handles...)
			handles = nil
			handlesMu.Unlock()
			cleanupTestProcessHandles(toClose)
			windowsLowPrioMu.Lock()
			_, stillInFlight := windowsLowPrioInFlight[cacheDir]
			delete(windowsLowPrioByDir, cacheDir)
			windowsLowPrioMu.Unlock()
			require.False(t, stillInFlight, "windowsLowPrioInFlight must be empty for %s", cacheDir)
		})

		wg.Add(1)
		go func() {
			defer wg.Done()
			exePath, quoted := ensureWindowsLowPriorityToolexec(ctx, cacheDir)
			resCh <- ensureRes{exePath: exePath, quoted: quoted}
		}()

		kv := waitAndParseReadyFile(t, probeReadyFile)
		probePID, err := strconv.Atoi(kv["PROBE_PID"])
		require.NoError(t, err, "PROBE_PID=%q", kv["PROBE_PID"])

		hProbe := openTestProcessHandle(probePID)
		handlesMu.Lock()
		handles = append(handles, hProbe)
		handlesMu.Unlock()

		require.Equal(t, fmt.Sprintf("0x%x", windows.IDLE_PRIORITY_CLASS), kv["PROBE_PRIO"],
			"helper --probe must run at IDLE_PRIORITY_CLASS")

		cancel()

		select {
		case res := <-resCh:
			require.Empty(t, res.exePath)
			require.Empty(t, res.quoted)
		case <-time.After(5 * time.Second):
			t.Fatal("ensureWindowsLowPriorityToolexec did not return promptly after probe cancel")
		}

		waitTestProcessExit(t, hProbe, 5*time.Second, "probe-sleeper.exe")

		_, statErr := os.Stat(buildReadyFile)
		require.True(t, os.IsNotExist(statErr),
			"probe cancellation must not fall through to a cold go build")
	})
}
