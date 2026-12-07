//go:build windows

package platform

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows"
)

const (
	toolexecWrapperVersion      = "v1"
	failedToolexecRetryInterval = 5 * time.Minute
	helperBuildTimeout          = 30 * time.Second
	helperProbeTimeout          = 5 * time.Second
	helperCmdWaitDelay          = time.Second
	toolexecBinaryPrefix        = "gortex-lowprio-toolexec-"
	toolexecBinarySuffix        = ".exe"
	windowsLowPrioWrapperGoMod  = "module gortex.internal/lowprio\n\ngo 1.21\n"
)

func helperBuildParallelism() int {
	n := runtime.NumCPU() / 4
	if procs := runtime.GOMAXPROCS(0); n > procs {
		n = procs
	}
	if n < 1 {
		n = 1
	}
	return n
}

type cachedToolexecEntry struct {
	exePath    string
	quoted     string
	retryAfter time.Time
}

var (
	windowsLowPrioMu       sync.Mutex
	windowsLowPrioByDir    = map[string]cachedToolexecEntry{}
	windowsLowPrioInFlight = map[string]chan struct{}{}
)

// LowPriorityToolexec returns a -toolexec wrapper command that runs wrapped Go
// toolchain subprocesses (compile, asm, cgo, link, etc.) at
// IDLE_PRIORITY_CLASS on Windows. Setting GORTEX_WINDOWS_LOWPRIO_TOOLEXEC to
// "0", "off", or "false" disables it.
//
// Lifecycle scope:
//   - Priority: each invocation launches its wrapped tool at
//     IDLE_PRIORITY_CLASS | CREATE_NO_WINDOW and best-effort lowers a verified
//     parent go.exe to IDLE_PRIORITY_CLASS so subsequent direct children of
//     go.exe (such as C compilers from cmd/go's Builder.ccompile) inherit idle
//     CPU priority.
//   - Cold preparation: cold helper builds and --probe checks honor ctx, cap
//     build parallelism to helperBuildParallelism(), and run at
//     IDLE_PRIORITY_CLASS inside a ProcessTree so cancellation terminates go.exe
//     and all child tool processes immediately. Caller cancellation never
//     populates the negative-cache retry cooldown.
//   - Parent-exit cleanup: each invocation places only itself, its wrapped
//     tool, and descendants of that wrapped tool into a per-invocation
//     JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE Job Object and terminates that job if
//     the verified parent go.exe exits. It does not own go.exe itself or
//     direct children spawned by go.exe outside -toolexec (e.g., direct gcc /
//     cc1 invocations); cancelling direct go.exe children belongs to the root
//     process launcher rather than a -toolexec wrapper.
//   - Cache lifetime: helper binaries are content-addressed under
//     <UserCacheDir>\gortex\toolexec and are never pruned across sibling
//     hashes at runtime, so a newer daemon never deletes a cached helper that
//     a long-running daemon still uses.
func LowPriorityToolexec(ctx context.Context) string {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return ""
	}
	if lowPriorityToolexecDisabled(os.Getenv("GORTEX_WINDOWS_LOWPRIO_TOOLEXEC")) {
		return ""
	}
	ucd, err := os.UserCacheDir()
	if err != nil || ucd == "" {
		return ""
	}
	return cachedWindowsLowPriorityToolexec(ctx, filepath.Clean(filepath.Join(ucd, "gortex", "toolexec")))
}

func cachedWindowsLowPriorityToolexec(ctx context.Context, cacheDir string) string {
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		if ctx.Err() != nil {
			return ""
		}
		windowsLowPrioMu.Lock()
		now := time.Now()
		if entry, ok := windowsLowPrioByDir[cacheDir]; ok {
			if entry.quoted == "" && now.Before(entry.retryAfter) {
				windowsLowPrioMu.Unlock()
				return ""
			}
			if entry.exePath != "" {
				if info, err := os.Stat(entry.exePath); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
					quoted := entry.quoted
					windowsLowPrioMu.Unlock()
					return quoted
				}
			}
		}
		if waitCh, busy := windowsLowPrioInFlight[cacheDir]; busy {
			windowsLowPrioMu.Unlock()
			select {
			case <-waitCh:
				continue
			case <-ctx.Done():
				return ""
			}
		}
		done := make(chan struct{})
		windowsLowPrioInFlight[cacheDir] = done
		windowsLowPrioMu.Unlock()

		return prepareWindowsLowPriorityToolexec(ctx, cacheDir, done)
	}
}

func prepareWindowsLowPriorityToolexec(ctx context.Context, cacheDir string, done chan struct{}) string {
	var (
		exePath string
		quoted  string
	)
	defer func() {
		windowsLowPrioMu.Lock()
		delete(windowsLowPrioInFlight, cacheDir)
		if quoted != "" {
			windowsLowPrioByDir[cacheDir] = cachedToolexecEntry{
				exePath: exePath,
				quoted:  quoted,
			}
		} else if ctx.Err() == nil {
			// Only cache genuine build/probe failures for the cooldown window;
			// caller cancellation must let the next attempt prepare immediately.
			windowsLowPrioByDir[cacheDir] = cachedToolexecEntry{
				retryAfter: time.Now().Add(failedToolexecRetryInterval),
			}
		}
		close(done)
		windowsLowPrioMu.Unlock()
	}()

	exePath, quoted = ensureWindowsLowPriorityToolexec(ctx, cacheDir)
	return quoted
}

func windowsLowPriorityToolexecPath(cacheDir string) string {
	sum := sha256.Sum256([]byte(
		toolexecWrapperVersion + "\x00" +
			runtime.Version() + "\x00" +
			runtime.GOOS + "/" + runtime.GOARCH + "\x00" +
			windowsLowPrioWrapperGoMod + "\x00" +
			windowsLowPrioWrapperMainSrc,
	))
	hash := hex.EncodeToString(sum[:8])
	return filepath.Join(cacheDir, toolexecBinaryPrefix+hash+toolexecBinarySuffix)
}

func runLowPriorityProcessTreeCommand(cmd *exec.Cmd) error {
	ConfigureBackgroundCommand(cmd)
	cmd.SysProcAttr.CreationFlags |= windows.IDLE_PRIORITY_CLASS
	cmd.WaitDelay = helperCmdWaitDelay
	tree := NewProcessTree(cmd)
	if err := tree.Start(); err != nil {
		return err
	}
	err := cmd.Wait()
	tree.Close()
	return err
}

// removeBuildTempDir retries os.RemoveAll briefly because Windows
// TerminateJobObject teardown is asynchronous: descendant processes (such as
// compile.exe / link.exe) can still hold open CWD handles on tmpDir for a
// short window after go.exe exits.
func removeBuildTempDir(tmpDir string) {
	for attempt := 0; attempt < 40; attempt++ {
		err := os.RemoveAll(tmpDir)
		if err == nil || os.IsNotExist(err) {
			return
		}
		if attempt == 39 {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func ensureWindowsLowPriorityToolexec(ctx context.Context, cacheDir string) (exePath, quoted string) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return "", ""
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		return "", ""
	}
	if cacheDir == "" || strings.ContainsAny(cacheDir, "\"\r\n") {
		return "", ""
	}
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return "", ""
	}

	exePath = windowsLowPriorityToolexecPath(cacheDir)
	quoted = QuoteGoToolexecArg(exePath)
	if quoted == "" {
		return "", ""
	}

	if info, err := os.Stat(exePath); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
		if probeLowPriorityToolexec(ctx, exePath) {
			return exePath, quoted
		}
		if ctx.Err() != nil {
			return "", ""
		}
	}

	tmpDir, err := os.MkdirTemp(cacheDir, "build-*")
	if err != nil {
		return "", ""
	}
	defer removeBuildTempDir(tmpDir)

	if err := os.WriteFile(filepath.Join(tmpDir, "go.mod"), []byte(windowsLowPrioWrapperGoMod), 0o600); err != nil {
		return "", ""
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "main.go"), []byte(windowsLowPrioWrapperMainSrc), 0o600); err != nil {
		return "", ""
	}

	stageExe := filepath.Join(tmpDir, "wrapper.exe")
	buildCtx, cancel := context.WithTimeout(ctx, helperBuildTimeout)
	defer cancel()
	cmd := exec.CommandContext(
		buildCtx,
		goBin,
		"build",
		"-p="+strconv.Itoa(helperBuildParallelism()),
		"-mod=readonly",
		"-trimpath",
		"-buildvcs=false",
		"-ldflags=-s -w",
		"-o", stageExe,
		".",
	)
	cmd.Dir = tmpDir
	cmd.Env = sanitizedWrapperBuildEnv(runtime.GOARCH)
	if err := runLowPriorityProcessTreeCommand(cmd); err != nil {
		return "", ""
	}

	if !probeLowPriorityToolexec(ctx, stageExe) {
		return "", ""
	}
	if !publishStageToolexec(ctx, stageExe, exePath) {
		return "", ""
	}
	return exePath, quoted
}

func sanitizedWrapperBuildEnv(goarch string) []string {
	return sanitizeWrapperBuildEnv(os.Environ(), goarch)
}

func sanitizeWrapperBuildEnv(env []string, goarch string) []string {
	out := make([]string, 0, len(env)+8)
	for _, entry := range env {
		if strings.HasPrefix(entry, "=") {
			out = append(out, entry)
			continue
		}
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			out = append(out, entry)
			continue
		}
		if isStrippedWrapperBuildEnvKey(key) {
			continue
		}
		out = append(out, entry)
	}
	return append(out,
		"CGO_ENABLED=0",
		"GOOS="+runtime.GOOS,
		"GOARCH="+goarch,
		"GOFLAGS=-mod=readonly",
		"GOTOOLCHAIN=local",
		"GOWORK=off",
		"GO111MODULE=on",
		"GOPROXY=off",
	)
}

func isStrippedWrapperBuildEnvKey(key string) bool {
	for _, stripped := range [...]string{
		"CGO_ENABLED",
		"GOOS",
		"GOARCH",
		"GOFLAGS",
		"GOTOOLCHAIN",
		"GOWORK",
		"GO111MODULE",
		"GOPROXY",
	} {
		if strings.EqualFold(key, stripped) {
			return true
		}
	}
	return false
}

func probeLowPriorityToolexec(ctx context.Context, exePath string) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, helperProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(probeCtx, exePath, "--probe")
	return runLowPriorityProcessTreeCommand(cmd) == nil
}

func publishStageToolexec(ctx context.Context, stageExe, exePath string) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	for attempt := 0; attempt < 10; attempt++ {
		if ctx.Err() != nil {
			return false
		}
		if err := os.Rename(stageExe, exePath); err == nil {
			return true
		}
		if info, statErr := os.Stat(exePath); statErr == nil && info.Mode().IsRegular() && info.Size() > 0 {
			if probeLowPriorityToolexec(ctx, exePath) {
				return true
			}
		}
		if ctx.Err() != nil {
			return false
		}
		if attempt == 9 {
			return false
		}
		timer := time.NewTimer(25 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
	return false
}

const windowsLowPrioWrapperMainSrc = `package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

const (
	idlePriorityClass                      = 0x00000040
	createNoWindow                         = 0x08000000
	processSetInformation                  = 0x0200
	processQueryLimitedInformation         = 0x1000
	synchronizeAccess                      = 0x00100000
	processNameNative                      = 0x00000001
	jobObjectLimitKillOnJobClose           = 0x00002000
	jobObjectExtendedLimitInformationClass = 9
	waitObject0                            = 0x00000000
	errInvalidParameter                    = syscall.Errno(87)
)

type processBasicInformation struct {
	ExitStatus                   uint32
	PebBaseAddress               uintptr
	AffinityMask                 uintptr
	BasePriority                 int32
	UniqueProcessId              uintptr
	InheritedFromUniqueProcessId uintptr
}

type jobObjectBasicLimitInformation struct {
	PerProcessUserTimeLimit int64
	PerJobUserTimeLimit     int64
	LimitFlags              uint32
	MinimumWorkingSetSize   uintptr
	MaximumWorkingSetSize   uintptr
	ActiveProcessLimit      uint32
	Affinity                uintptr
	PriorityClass           uint32
	SchedulingClass         uint32
}

type ioCounters struct {
	ReadOperationCount  uint64
	WriteOperationCount uint64
	OtherOperationCount uint64
	ReadTransferCount   uint64
	WriteTransferCount  uint64
	OtherTransferCount  uint64
}

// On 386, jobObjectBasicLimitInformation is 44 bytes (Go aligns int64 to
// 4 bytes on 386), whereas Win32 LARGE_INTEGER aligns IO_COUNTERS to 8
// bytes at offset 48. Placing the conditional [0]/[1]uint32 pad BEFORE
// IoInfo (non-trailing!) yields IoInfo=64, Sizeof=144 on amd64/arm64 and
// IoInfo=48, Sizeof=112 on 386, matching x/sys/windows byte-for-byte.
type jobObjectExtendedLimitInformation struct {
	BasicLimitInformation jobObjectBasicLimitInformation
	_                     [(8 - unsafe.Sizeof(uintptr(0))) / 4]uint32
	IoInfo                ioCounters
	ProcessMemoryLimit    uintptr
	JobMemoryLimit        uintptr
	PeakProcessMemoryUsed uintptr
	PeakJobMemoryUsed     uintptr
}

const (
	expectedPBIParentOffset = 5 * unsafe.Sizeof(uintptr(0))
	expectedPBISize         = 6 * unsafe.Sizeof(uintptr(0))
	expectedIoInfoOffset    = 48 + 16*(unsafe.Sizeof(uintptr(0))/8)
	expectedExtendedSize    = expectedIoInfoOffset + 48 + 4*unsafe.Sizeof(uintptr(0))
)

var (
	_ [expectedPBIParentOffset - unsafe.Offsetof(processBasicInformation{}.InheritedFromUniqueProcessId)]byte
	_ [unsafe.Offsetof(processBasicInformation{}.InheritedFromUniqueProcessId) - expectedPBIParentOffset]byte
	_ [expectedPBISize - unsafe.Sizeof(processBasicInformation{})]byte
	_ [unsafe.Sizeof(processBasicInformation{}) - expectedPBISize]byte
	_ [expectedIoInfoOffset - unsafe.Offsetof(jobObjectExtendedLimitInformation{}.IoInfo)]byte
	_ [unsafe.Offsetof(jobObjectExtendedLimitInformation{}.IoInfo) - expectedIoInfoOffset]byte
	_ [expectedExtendedSize - unsafe.Sizeof(jobObjectExtendedLimitInformation{})]byte
	_ [unsafe.Sizeof(jobObjectExtendedLimitInformation{}) - expectedExtendedSize]byte
)

var (
	ntdll    = syscall.NewLazyDLL("ntdll.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")

	procNtQueryInformationProcess = ntdll.NewProc("NtQueryInformationProcess")
	procCreateJobObjectW          = kernel32.NewProc("CreateJobObjectW")
	procSetInformationJobObject   = kernel32.NewProc("SetInformationJobObject")
	procAssignProcessToJobObject  = kernel32.NewProc("AssignProcessToJobObject")
	procTerminateJobObject        = kernel32.NewProc("TerminateJobObject")
	procSetPriorityClass          = kernel32.NewProc("SetPriorityClass")
	procQueryFullProcessImageName = kernel32.NewProc("QueryFullProcessImageNameW")
	procCreateEventW              = kernel32.NewProc("CreateEventW")
	procSetEvent                  = kernel32.NewProc("SetEvent")
	procWaitForMultipleObjects    = kernel32.NewProc("WaitForMultipleObjects")
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--probe" {
		os.Exit(0)
	}
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: gortex-lowprio-toolexec <tool> [args...]")
		os.Exit(2)
	}

	hParent, parentDead := openVerifiedParentGo()
	if parentDead {
		os.Exit(1)
	}

	hJob := assignKillOnCloseJob()

	cmd := exec.Command(os.Args[1], os.Args[2:]...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: idlePriorityClass | createNoWindow,
	}
	if err := cmd.Start(); err != nil {
		if hParent != 0 {
			_ = syscall.CloseHandle(hParent)
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	var (
		hStop     syscall.Handle
		watchDone chan struct{}
	)
	if hParent != 0 && procCreateEventW.Find() == nil && procSetEvent.Find() == nil && procWaitForMultipleObjects.Find() == nil {
		ev, _, _ := procCreateEventW.Call(0, 1, 0, 0)
		if ev != 0 {
			hStop = syscall.Handle(ev)
			watchDone = make(chan struct{})
			go func() {
				defer close(watchDone)
				handles := [2]syscall.Handle{hParent, hStop}
				r0, _, _ := procWaitForMultipleObjects.Call(2, uintptr(unsafe.Pointer(&handles[0])), 0, syscall.INFINITE)
				if r0 == waitObject0 {
					if hJob != 0 && procTerminateJobObject.Find() == nil {
						_, _, _ = procTerminateJobObject.Call(uintptr(hJob), 1)
					}
					_ = cmd.Process.Kill()
				}
			}()
		}
	}

	err := cmd.Wait()
	if watchDone != nil {
		_, _, _ = procSetEvent.Call(uintptr(hStop))
		<-watchDone
		_ = syscall.CloseHandle(hStop)
	}
	if hParent != 0 {
		_ = syscall.CloseHandle(hParent)
	}
	if err != nil {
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
	os.Exit(0)
}

func parentProcessID(currentProcess syscall.Handle) uint32 {
	if procNtQueryInformationProcess.Find() == nil {
		var pbi processBasicInformation
		var retLen uint32
		r0, _, _ := procNtQueryInformationProcess.Call(
			uintptr(currentProcess),
			0,
			uintptr(unsafe.Pointer(&pbi)),
			unsafe.Sizeof(pbi),
			uintptr(unsafe.Pointer(&retLen)),
		)
		if uint32(r0) == 0 && pbi.InheritedFromUniqueProcessId > 0 && uint64(pbi.InheritedFromUniqueProcessId) <= 0xFFFFFFFF {
			return uint32(pbi.InheritedFromUniqueProcessId)
		}
	}
	if ppid := os.Getppid(); ppid > 0 {
		return uint32(ppid)
	}
	return 0
}

// assignKillOnCloseJob places this wrapper process into a per-invocation Job
// Object configured with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE so the wrapped
// tool and any descendants it spawns are terminated if the wrapper exits or
// terminates the job on parent go.exe exit. The job intentionally owns only
// this wrapper's subtree (not parent go.exe or direct non-toolexec children
// of go.exe). Once returned non-zero, hJob must not be closed in user space
// before os.Exit, or closing the last handle would terminate currentProcess
// with exit code 0 and clobber non-zero wrapped tool exit codes.
func assignKillOnCloseJob() syscall.Handle {
	if procCreateJobObjectW.Find() != nil || procSetInformationJobObject.Find() != nil || procAssignProcessToJobObject.Find() != nil {
		return 0
	}
	h, _, _ := procCreateJobObjectW.Call(0, 0)
	if h == 0 {
		return 0
	}
	hJob := syscall.Handle(h)
	var info jobObjectExtendedLimitInformation
	info.BasicLimitInformation.LimitFlags = jobObjectLimitKillOnJobClose
	r0, _, _ := procSetInformationJobObject.Call(
		uintptr(hJob),
		jobObjectExtendedLimitInformationClass,
		uintptr(unsafe.Pointer(&info)),
		unsafe.Sizeof(info),
	)
	if r0 == 0 {
		_ = syscall.CloseHandle(hJob)
		return 0
	}
	currentProcess, err := syscall.GetCurrentProcess()
	if err != nil {
		_ = syscall.CloseHandle(hJob)
		return 0
	}
	r0, _, _ = procAssignProcessToJobObject.Call(uintptr(hJob), uintptr(currentProcess))
	if r0 == 0 {
		_ = syscall.CloseHandle(hJob)
		return 0
	}
	return hJob
}

// openVerifiedParentGo verifies that the parent process is a live go.exe
// (guarding against PID reuse and terminated-but-unreaped handles), lowers
// its priority class to IDLE_PRIORITY_CLASS on a best-effort basis so
// subsequent direct go.exe children inherit idle priority, and returns its
// handle so the watcher can terminate this wrapper's wrapped-tool job if
// go.exe exits.
func openVerifiedParentGo() (hParent syscall.Handle, parentDead bool) {
	currentProcess, err := syscall.GetCurrentProcess()
	if err != nil {
		return 0, false
	}
	ppid := parentProcessID(currentProcess)
	if ppid == 0 {
		return 0, false
	}

	canSetPriority := true
	hParent, err = syscall.OpenProcess(processQueryLimitedInformation|processSetInformation|synchronizeAccess, false, ppid)
	if err != nil && errors.Is(err, syscall.ERROR_ACCESS_DENIED) {
		canSetPriority = false
		hParent, err = syscall.OpenProcess(processQueryLimitedInformation|synchronizeAccess, false, ppid)
	}
	if err != nil {
		if errors.Is(err, errInvalidParameter) {
			return 0, true
		}
		return 0, false
	}

	var parentCreation, parentExit, parentKernel, parentUser syscall.Filetime
	var selfCreation, selfExit, selfKernel, selfUser syscall.Filetime
	if syscall.GetProcessTimes(hParent, &parentCreation, &parentExit, &parentKernel, &parentUser) != nil ||
		syscall.GetProcessTimes(currentProcess, &selfCreation, &selfExit, &selfKernel, &selfUser) != nil {
		_ = syscall.CloseHandle(hParent)
		return 0, false
	}
	if filetimeUint64(parentCreation) > filetimeUint64(selfCreation) {
		_ = syscall.CloseHandle(hParent)
		return 0, true
	}

	imagePath, ok := queryProcessImageName(hParent)
	if !ok {
		if s, waitErr := syscall.WaitForSingleObject(hParent, 0); waitErr == nil && s == waitObject0 {
			_ = syscall.CloseHandle(hParent)
			return 0, true
		}
		_ = syscall.CloseHandle(hParent)
		return 0, false
	}
	if !strings.EqualFold(filepath.Base(imagePath), "go.exe") {
		_ = syscall.CloseHandle(hParent)
		return 0, false
	}

	if s, waitErr := syscall.WaitForSingleObject(hParent, 0); waitErr == nil && s == waitObject0 {
		_ = syscall.CloseHandle(hParent)
		return 0, true
	}

	if canSetPriority && procSetPriorityClass.Find() == nil {
		_, _, _ = procSetPriorityClass.Call(uintptr(hParent), idlePriorityClass)
	}
	return hParent, false
}

func queryProcessImageName(h syscall.Handle) (string, bool) {
	if procQueryFullProcessImageName.Find() != nil {
		return "", false
	}
	query := func(flags uint32) (string, error) {
		for _, size := range [...]uint32{1024, 4096, 32768} {
			buf := make([]uint16, size)
			n := size
			r0, _, e1 := procQueryFullProcessImageName.Call(
				uintptr(h),
				uintptr(flags),
				uintptr(unsafe.Pointer(&buf[0])),
				uintptr(unsafe.Pointer(&n)),
			)
			if r0 != 0 {
				return syscall.UTF16ToString(buf[:n]), nil
			}
			if errors.Is(e1, syscall.ERROR_INSUFFICIENT_BUFFER) {
				continue
			}
			return "", e1
		}
		return "", syscall.ERROR_INSUFFICIENT_BUFFER
	}
	if name, err := query(processNameNative); err == nil && name != "" {
		return name, true
	}
	if name, err := query(0); err == nil && name != "" {
		return name, true
	}
	return "", false
}

func filetimeUint64(ft syscall.Filetime) uint64 {
	return uint64(ft.HighDateTime)<<32 | uint64(ft.LowDateTime)
}
`
