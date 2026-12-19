package indexer

// dirtyChainReasonProducers names, for every fallback reason, the test that
// produces it and asserts it was produced. Parent selection produces all but
// one; fold_unverified comes only from the inline fold's background check.
var dirtyChainReasonProducers = map[string]string{
	dirtyChainFallbackCleanCheckout:             "TestSelectDirtyParentReasonCodes",
	dirtyChainFallbackNoParent:                  "TestSelectDirtyParentReasonCodes",
	dirtyChainFallbackParentManifestMissing:     "TestSelectDirtyParentReasonCodes",
	dirtyChainFallbackPolicyChanged:             "TestSelectDirtyParentReasonCodes",
	dirtyChainFallbackDependencyManifestChanged: "TestSelectDirtyParentReasonCodes",
	dirtyChainFallbackHeadOrBaseMoved:           "TestSelectDirtyParentReasonCodes",
	dirtyChainFallbackChainDepthExhausted:       "TestSelectDirtyParentReasonCodes",
	dirtyChainFallbackDeltaNotSmaller:           "TestSelectDirtyParentReasonCodes",
	dirtyChainFallbackClosureTruncatedParent:    "TestSelectDirtyParentReasonCodes",
	dirtyChainFallbackSymlinkOrSubmoduleChanged: "TestSelectDirtyParentReasonCodes",
	dirtyChainFallbackFoldUnverified:            "TestUnverifiedInlineFoldSendsTheNextBuildDirect",
}
