package indexer

import (
	"testing"
	"time"
)

func shortAnalysisQuiet(t *testing.T) {
	t.Helper()
	oldQuiet, oldPoll := analysisQuiet, analysisEditCyclePoll
	analysisQuiet, analysisEditCyclePoll = 20*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { analysisQuiet, analysisEditCyclePoll = oldQuiet, oldPoll })
}
