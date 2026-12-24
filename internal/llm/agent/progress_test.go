package agent

import (
	"context"
	"sync"
	"testing"

	"github.com/zzet/gortex/internal/progress"
)

type stepRecorder struct {
	mu     sync.Mutex
	stages []string
	totals []int
}

func (r *stepRecorder) Report(stage string, current, total int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stages = append(r.stages, stage)
	r.totals = append(r.totals, total)
}

// TestRunReportsOneProgressTickPerStep: a long ask must show where it is, so
// each executed tool step reports once through the context's reporter.
func TestRunReportsOneProgressTickPerStep(t *testing.T) {
	ag, err := New(&toolLoopProvider{}, []Tool{{
		Name: "noop", Description: "does nothing",
		Run: func(map[string]any) (string, error) { return "ok", nil },
	}})
	if err != nil {
		t.Fatal(err)
	}
	rec := &stepRecorder{}
	ctx := progress.WithReporter(context.Background(), rec)
	if _, _, runErr := ag.Run(ctx, "", "loop", 3); runErr == nil {
		t.Fatal("expected the non-finalizing loop to exhaust maxSteps")
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.stages) != 3 {
		t.Fatalf("progress ticks = %d (%v), want one per step (3)", len(rec.stages), rec.stages)
	}
	for i, stage := range rec.stages {
		if stage != "ask: noop" || rec.totals[i] != 3 {
			t.Fatalf("tick %d = %q total %d, want \"ask: noop\" of 3", i, stage, rec.totals[i])
		}
	}
}
