package mcp

func captureTestRow(id, file string) localizationDigestRow {
	return localizationDigestRow{
		ID:         id,
		Name:       id,
		Kind:       "method",
		File:       file,
		Line:       17,
		Provenance: "capture_test",
	}
}
