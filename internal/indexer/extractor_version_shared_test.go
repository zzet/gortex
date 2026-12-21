package indexer

import (
	"encoding/json"
	"testing"
)

// snapshotJSON renders the shape a real previous release persisted — the FULL
// per-language snapshot extractorVersionsSnapshot() writes — with the given
// overrides applied and the named languages removed. A stored row is never
// partial in production (persistRepoIndexState marshals the whole map and
// persistExtractorVersion only adds to it), so a test that feeds a two-key map
// is testing a shape the field never produces.
func snapshotJSON(t *testing.T, overrides map[string]int, drop ...string) string {
	t.Helper()
	m := extractorVersionsSnapshot()
	for _, lang := range drop {
		delete(m, lang)
	}
	for lang, v := range overrides {
		m[lang] = v
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	return string(b)
}
