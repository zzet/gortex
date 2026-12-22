package indexer

func fastPathGenerationIdentity(layerID string) GenerationIdentity {
	return GenerationIdentity{
		OwnerKind:            "dedicated_graph",
		GraphID:              "graph",
		LayerID:              layerID,
		CheckoutID:           "checkout",
		GenerationKind:       CommitLayerGenerationKind,
		LowerViewFingerprint: "lower",
		TreeOID:              "tree",
		ProvenanceCommitOID:  "commit",
		ConfigHash:           "config",
		ExtractorVersions:    "extractors",
		ResolverVersion:      "resolver",
		CreatedAt:            1,
	}
}
