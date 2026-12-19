package mcp

func firstCallEvidence(id, name, file, source string) localizationEvidence {
	return localizationEvidence{
		Rank: 1, ID: id, Name: name, QualName: name, Kind: "method",
		File: file, Line: 12, Signature: "func " + name + "(path string) ([]byte, error)",
		Source: source,
	}
}
