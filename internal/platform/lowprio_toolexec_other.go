//go:build !windows

package platform

// LowPriorityToolexec returns a -toolexec wrapper command for running Go
// toolchain subprocesses at idle/background CPU priority on Windows. Non-Windows
// platforms use OS-native wrappers (taskpolicy / nice) in callers.
func LowPriorityToolexec() string {
	return ""
}
