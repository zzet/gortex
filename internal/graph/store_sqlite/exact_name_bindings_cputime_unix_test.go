//go:build unix

package store_sqlite

import (
	"syscall"
	"time"
)

// processCPUTime is the user plus system CPU time this process has used. A
// benchmark reports it per operation because wall time on a shared host
// measures the other tenants as much as the code.
func processCPUTime() time.Duration {
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		return 0
	}
	return time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
}
