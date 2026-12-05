//go:build !windows

package platform

import "context"

// LowPriorityToolexec returns a -toolexec wrapper command for running wrapped
// Go toolchain subprocesses at idle/background CPU priority on Windows (with
// parent-exit Job Object cleanup scoped to wrapped tools and their
// descendants). Non-Windows platforms use OS-native wrappers (taskpolicy /
// nice) in callers.
func LowPriorityToolexec(context.Context) string {
	return ""
}
