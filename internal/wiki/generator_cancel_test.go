package wiki

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/zzet/gortex/internal/analysis"
)

// TestGenerator_CancelledWritesNothing: a run whose context has ended must
// fail with the context's error and leave no pages on disk, rather than
// render and flush a wiki for a caller that has gone.
func TestGenerator_CancelledWritesNothing(t *testing.T) {
	g := buildToyGraph()
	communities := analysis.DetectCommunities(g)
	tmp := t.TempDir()
	gen := New(Inputs{
		Graph:       g,
		Communities: communities,
		Processes:   analysis.DiscoverProcesses(g),
		Hotspots:    analysis.FindHotspots(g, communities, 0),
		Cycles:      analysis.DetectCycles(g, communities, ""),
	}, Options{OutputDir: tmp, Repo: "toy", MinCommunity: 1})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := gen.Generate(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Generate err = %v, want context.Canceled", err)
	}
	entries, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("cancelled run wrote %d entries to the output dir", len(entries))
	}
}
