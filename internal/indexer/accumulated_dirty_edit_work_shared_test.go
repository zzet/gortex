package indexer

import (
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

type accumulatedEditCase string

const (
	accumulatedEditBody    accumulatedEditCase = "body"
	accumulatedEditComment accumulatedEditCase = "comment"
)

type accumulatedReportSummary struct {
	ChangedFiles     int      `json:"changed_files"`
	AddedFiles       int      `json:"added_files"`
	DeletedFiles     int      `json:"deleted_files"`
	ClosureFiles     int      `json:"closure_files"`
	ClosurePaths     []string `json:"closure_paths"`
	ClosureTruncated bool     `json:"closure_truncated"`
	IndexedFiles     int      `json:"indexed_files"`
	ContextPaths     []string `json:"context_paths"`
	RetainedPaths    []string `json:"context_retained_paths"`
	NodeCount        int      `json:"node_count"`
	EdgeCount        int      `json:"edge_count"`
	ReplaceMasks     int      `json:"replace_masks"`
	DeleteMasks      int      `json:"delete_masks"`
	PlanningMS       float64  `json:"planning_ms"`
	DurationMS       float64  `json:"duration_ms"`
}

func summarizeBuildReport(r BuildReport) accumulatedReportSummary {
	return accumulatedReportSummary{
		ChangedFiles: r.ChangedFiles, AddedFiles: r.AddedFiles, DeletedFiles: r.DeletedFiles,
		ClosureFiles: r.ClosureFiles, ClosurePaths: r.ClosurePaths, ClosureTruncated: r.ClosureTruncated,
		IndexedFiles: len(r.IndexedPaths), ContextPaths: r.ContextPaths, RetainedPaths: r.ContextRetainedPaths,
		NodeCount: r.NodeCount, EdgeCount: r.EdgeCount, ReplaceMasks: r.ReplaceMasks, DeleteMasks: r.DeleteMasks,
		PlanningMS: ms(r.PlanningDuration), DurationMS: ms(r.Duration),
	}
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func accumulatedEditSizes(t *testing.T) []int {
	t.Helper()
	raw := os.Getenv("GX_SUBSECOND_SIZES")
	if raw == "" {
		return []int{1, 25, 200}
	}
	var sizes []int
	for _, part := range strings.Split(raw, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || n < 1 || n > accumulatedDirtyUnits {
			t.Fatalf("GX_SUBSECOND_SIZES entry %q is not in 1..%d", part, accumulatedDirtyUnits)
		}
		sizes = append(sizes, n)
	}
	return sizes
}

// accumulatedGenerationStride is how many accumulated edits land between two
// intermediate working-tree builds. Every edit gets its own generation up to
// 25 accumulated files; above that the default builds one generation per
// n/25 edits (and always one after the last), which keeps a 200-file run
// inside the per-test budget. GX_SUBSECOND_EVERY_EDIT=1 restores one build
// per edit at every size.
//
// The stride cannot change the captured generation today: a working-tree
// build plans against the committed corpus, not against the previous dirty
// generation, so its inputs are the checkout state alone. Once a build plans
// against the previous published dirty state, run with
// GX_SUBSECOND_EVERY_EDIT=1 so every ancestor is exercised.
func accumulatedGenerationStride(n int) int {
	if os.Getenv("GX_SUBSECOND_EVERY_EDIT") == "1" || n <= 25 {
		return 1
	}
	return max(1, n/25)
}
