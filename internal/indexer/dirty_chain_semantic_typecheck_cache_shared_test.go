package indexer

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// semanticWriteUnitRevision writes unit i with a body edit unique to
// revision k (a body-only change against every earlier revision).
func semanticWriteUnitRevision(t *testing.T, repoDir string, layout accumulatedDirtyLayout, i, k int) {
	t.Helper()
	src := strings.Replace(semanticBindingUnitSource(layout, i, true, false), "\tv += 1\n", fmt.Sprintf("\tv += %d\n", k+2), 1)
	full := filepath.Join(repoDir, filepath.FromSlash(accumulatedDirtyUnitPath(layout, i)))
	if err := os.WriteFile(full, []byte(src), 0o644); err != nil {
		t.Fatalf("write unit %d revision %d: %v", i, k, err)
	}
}
