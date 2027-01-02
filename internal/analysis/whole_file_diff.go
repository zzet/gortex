package analysis

import (
	"math"
	"slices"
)

// WholeFileDiff is the diff of a comparison that knows which files changed but
// not which lines, as when only a hash of the older text was kept. It has no
// hunks. A symbol join takes every symbol the graph holds for a modified or
// deleted file.
func WholeFileDiff(changes []FileChange) *DiffResult {
	diff := &DiffResult{FileChanges: changes}
	for _, change := range changes {
		diff.ChangedFiles = append(diff.ChangedFiles, change.Path)
		if change.Kind == FileModified {
			diff.matchSpans = append(diff.matchSpans, MatchSpan{FilePath: change.Path, StartLine: 1, EndLine: math.MaxInt})
		}
	}
	slices.Sort(diff.ChangedFiles)
	return diff
}
