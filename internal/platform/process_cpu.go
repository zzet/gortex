package platform

import (
	"errors"
	"time"
)

// ErrProcessCPUUnavailable means this platform has no supported process CPU
// endpoint. A failed/unavailable sample must not become a measured zero.
var ErrProcessCPUUnavailable = errors.New("process CPU time unavailable on this platform")

var errInvalidProcessCPUTime = errors.New("invalid process CPU time")

// ProcessCPUMark is one ProcessCPUTime sample to measure a span from. The zero
// value is a failed sample.
type ProcessCPUMark struct {
	cpu       time.Duration
	available bool
}

// MarkProcessCPU samples the process CPU time.
func MarkProcessCPU() ProcessCPUMark {
	cpu, err := ProcessCPUTime()
	return ProcessCPUMark{cpu: cpu, available: err == nil}
}

// Since is the process CPU spent from start to m. ok is false when either
// sample failed: the span is then unknown, not zero.
func (m ProcessCPUMark) Since(start ProcessCPUMark) (used time.Duration, ok bool) {
	if !m.available || !start.available {
		return 0, false
	}
	return m.cpu - start.cpu, true
}
