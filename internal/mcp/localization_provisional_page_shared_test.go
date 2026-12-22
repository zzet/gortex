package mcp

import "testing"

func provisionalTestDigest(t *testing.T, rows ...localizationDigestRow) *localizationEvidenceDigest {
	t.Helper()
	digest := &localizationEvidenceDigest{Evidence: rows}
	rebuildLocalizationDigestSkeleton(digest)
	refreshLocalizationDigestResponses(digest, "loading a stored record leaves the path empty", nil)
	return digest
}

func provisionalTestRow() localizationDigestRow {
	return localizationDigestRow{
		Rank: 1, ID: "repo/storage/disk.go::DiskStorage.Load", Name: "DiskStorage.Load",
		QualName: "storage.DiskStorage.Load", Kind: "method", File: "storage/disk.go", Line: 42,
	}
}
