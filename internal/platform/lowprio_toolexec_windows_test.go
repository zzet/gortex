//go:build windows

package platform

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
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

func TestWindowsLowPriorityToolexecChildPriorityCacheReuseAndAgedPruning(t *testing.T) {
	cacheDir := filepath.Join(t.TempDir(), "dir with 'spaces' and quotes")
	exePath, quoted := ensureWindowsLowPriorityToolexec(cacheDir)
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
	exePath2, quoted2 := ensureWindowsLowPriorityToolexec(cacheDir)
	require.Equal(t, exePath, exePath2)
	require.Equal(t, quoted, quoted2)
	vol2, hi2, lo2 := fileObjectIdentity(t, exePath2)
	require.Equal(t, [3]uint32{vol1, hi1, lo1}, [3]uint32{vol2, hi2, lo2},
		"second ensureWindowsLowPriorityToolexec call must reuse existing file without rebuilding")

	oldSibling := filepath.Join(cacheDir, "gortex-lowprio-toolexec-deadbeef.exe")
	recentSibling := filepath.Join(cacheDir, "gortex-lowprio-toolexec-recent00.exe")
	require.NoError(t, os.WriteFile(oldSibling, []byte("old"), 0o600))
	require.NoError(t, os.WriteFile(recentSibling, []byte("recent"), 0o600))
	now := time.Now()
	oldTime := now.Add(-8 * 24 * time.Hour)
	recentTime := now.Add(-1 * time.Hour)
	require.NoError(t, os.Chtimes(oldSibling, oldTime, oldTime))
	require.NoError(t, os.Chtimes(recentSibling, recentTime, recentTime))

	exePath3, _ := ensureWindowsLowPriorityToolexec(cacheDir)
	require.Equal(t, exePath, exePath3)
	_, err := os.Stat(oldSibling)
	require.True(t, os.IsNotExist(err), "8-day-old sibling wrapper should be pruned")
	_, err = os.Stat(recentSibling)
	require.NoError(t, err, "1-hour-old sibling wrapper must be preserved for concurrent daemons")
}

func TestWindowsLowPriorityToolexecFollowsLocalAppDataAndRecoversDeletedBinary(t *testing.T) {
	t.Setenv("GORTEX_WINDOWS_LOWPRIO_TOOLEXEC", "")

	dir1 := t.TempDir()
	t.Setenv("LocalAppData", dir1)
	quoted1 := LowPriorityToolexec()
	require.NotEmpty(t, quoted1)
	exe1 := unquoteGoToolexecArg(quoted1)
	require.True(t, strings.HasPrefix(strings.ToLower(filepath.Clean(exe1)), strings.ToLower(filepath.Clean(dir1))),
		"expected %q inside %q", exe1, dir1)
	require.True(t, probeLowPriorityToolexec(exe1))

	require.NoError(t, os.RemoveAll(dir1))

	dir2 := t.TempDir()
	t.Setenv("LocalAppData", dir2)
	quoted2 := LowPriorityToolexec()
	require.NotEmpty(t, quoted2)
	exe2 := unquoteGoToolexecArg(quoted2)
	require.True(t, strings.HasPrefix(strings.ToLower(filepath.Clean(exe2)), strings.ToLower(filepath.Clean(dir2))),
		"expected %q inside %q", exe2, dir2)
	require.True(t, probeLowPriorityToolexec(exe2))

	require.NoError(t, os.Remove(exe2))
	_, err := os.Stat(exe2)
	require.True(t, os.IsNotExist(err))

	quoted3 := LowPriorityToolexec()
	require.Equal(t, quoted2, quoted3)
	exe3 := unquoteGoToolexecArg(quoted3)
	require.True(t, probeLowPriorityToolexec(exe3))
}

func TestWindowsLowPriorityToolexecLowersParentGoAndKillsChildrenOnParentExit(t *testing.T) {
	cacheDir := t.TempDir()
	exePath, _ := ensureWindowsLowPriorityToolexec(cacheDir)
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

func main() {
	if len(os.Args) < 2 {
		os.Exit(2)
	}
	switch os.Args[1] {
	case "noop":
		os.Exit(0)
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
		cmd := exec.Command(wrapper, os.Args[3:]...)
		if err := cmd.Run(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(3)
		}
		cur, _ := syscall.GetCurrentProcess()
		prio, _, _ := procGetPriorityClass.Call(uintptr(cur))
		fmt.Printf("0x%x\n", prio)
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
		require.Equal(t, fmt.Sprintf("0x%x", windows.IDLE_PRIORITY_CLASS), strings.TrimSpace(string(out)),
			"wrapper must lower verified parent go.exe to IDLE_PRIORITY_CLASS")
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
	exePath, quoted := ensureWindowsLowPriorityToolexec(cacheDir)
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
