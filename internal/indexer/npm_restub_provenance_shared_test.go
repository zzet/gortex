package indexer

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// advanceMtimeWrite writes content and strictly advances path's mtime past
// max(prevModTime, time.Now()) + 2s so consecutive edits in fast tests never
// tie on filesystem timestamp granularity.
func advanceMtimeWrite(t *testing.T, path, content string) {
	t.Helper()
	var prev time.Time
	if info, err := os.Stat(path); err == nil {
		prev = info.ModTime()
	}
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	base := time.Now()
	if prev.After(base) {
		base = prev
	}
	future := base.Add(2 * time.Second)
	require.NoError(t, os.Chtimes(path, future, future))
}
