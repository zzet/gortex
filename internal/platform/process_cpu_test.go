//go:build unix || windows

package platform

import "testing"

func TestProcessCPUTimeCurrentProcessMonotonic(t *testing.T) {
	before, err := ProcessCPUTime()
	if err != nil {
		t.Fatalf("first current-process sample: %v", err)
	}
	after, err := ProcessCPUTime()
	if err != nil {
		t.Fatalf("second current-process sample: %v", err)
	}
	if before < 0 || after < before {
		t.Fatalf("invalid CPU progression: %s -> %s", before, after)
	}
}

func TestProcessCPUMarkWithoutASampleIsUnavailable(t *testing.T) {
	start := MarkProcessCPU()
	if used, ok := MarkProcessCPU().Since(start); !ok || used < 0 {
		t.Fatalf("a measured span: got %s, %t", used, ok)
	}
	if _, ok := MarkProcessCPU().Since(ProcessCPUMark{}); ok {
		t.Fatal("a span from a failed sample is reported as measured")
	}
	if _, ok := (ProcessCPUMark{}).Since(start); ok {
		t.Fatal("a span to a failed sample is reported as measured")
	}
}
