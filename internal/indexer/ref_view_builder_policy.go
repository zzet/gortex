package indexer

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"

	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/parser/languages"
)

// refViewBuilderPolicy covers the inputs to runPass that the repository's
// config and the binary's extractor/resolver versions cannot attest to.
func refViewBuilderPolicy(b *SparseGenerationBuilder) string {
	idx := Indexer{config: b.Config}
	// The daemon installs extractors from its own config, not b.Config.
	// Neither arbitrary registrations nor a worker's separate registry and
	// quarantine can be certified here. Keep their reuse selector-local.
	if !languages.HasBuiltinPolicy(b.Registry) || idx.crashIsolationEnabled() {
		return "unhashable-registry"
	}
	configHash := indexConfigHash(b.Config)
	if strings.HasPrefix(configHash, "unhashable-") {
		return configHash
	}
	// Use the pass's effective settings, including environment overrides.
	encoded, err := json.Marshal(struct {
		Index               string
		ExternalCalls       bool
		SpeculativeDispatch bool
		ReconcileSources    bool
		EventBus            []contracts.EventBusBoundary
	}{
		Index:               configHash,
		ExternalCalls:       idx.externalCallSynthesisEnabled(),
		SpeculativeDispatch: idx.speculativeDispatchEnabled(),
		ReconcileSources:    os.Getenv("GORTEX_RESOLVE_FROM_RECONCILE") != "0",
		EventBus:            idx.eventBusBoundaries(),
	})
	if err != nil {
		return "unhashable-builder-policy"
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}
