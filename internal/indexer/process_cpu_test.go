//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/zzet/gortex/internal/platform"
)

// burnProcessCPU works until the process CPU time has moved: Windows counts it
// in clock ticks of about 16 ms.
func burnProcessCPU(t *testing.T) {
	t.Helper()
	if _, err := platform.ProcessCPUTime(); err != nil {
		t.Skipf("no process CPU time here: %v", err)
	}
	start := platform.MarkProcessCPU()
	for used := time.Duration(0); used <= 0; used, _ = platform.MarkProcessCPU().Since(start) {
	}
}

func lapFieldValues(fields []zap.Field) map[string]any {
	enc := zapcore.NewMapObjectEncoder()
	for _, field := range fields {
		field.AddTo(enc)
	}
	return enc.Fields
}

func TestPrepublishReportsTheProcessCPU(t *testing.T) {
	var report BuildReport
	if err := (&SparseGenerationBuilder{}).measurePrepublish(&report, func() error {
		burnProcessCPU(t)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if ms := report.PrepublishIO["cpu_ms"]; ms <= 0 {
		t.Fatalf("a check that used CPU reports cpu_ms %v", ms)
	}
}

func TestApplyLapReportsTheProcessCPU(t *testing.T) {
	idx := &Indexer{}
	start := idx.applyLapSplitMark()
	burnProcessCPU(t)
	fields := applyLapSplitFields("step", start, idx.applyLapSplitMark())
	if ms := lapFieldValues(fields)["step_cpu_ms"]; ms == nil || ms.(float64) <= 0 {
		t.Fatalf("a step that used CPU reports step_cpu_ms %v", ms)
	}
}

// A mark without a CPU sample leaves the field out: a zero reads as measured.
func TestApplyLapLeavesOutAnUnavailableProcessCPU(t *testing.T) {
	values := lapFieldValues(applyLapSplitFields("step", applyLapSplit{}, applyLapSplit{}))
	if ms, ok := values["step_cpu_ms"]; ok {
		t.Fatalf("step_cpu_ms is %v without a sample", ms)
	}
	if _, ok := values["step_lock_wait_ms"]; !ok {
		t.Fatalf("the step's other fields are gone: %v", values)
	}
}
