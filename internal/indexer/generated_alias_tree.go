package indexer

import (
	"github.com/zzet/gortex/internal/parser/tsalias"
)

// committedAliasReading is one committed tree with the gitignored generated
// configs the main checkout supplies laid over it, read once for that build.
type committedAliasReading struct {
	tree      tsalias.Tree
	generated *tsalias.GeneratedInputs
}

// committedAliasTree returns the tree the alias loaders read for a committed
// build. When the snapshot already carries generated inputs captured during
// identity calculation, those exact bytes are reused so the identity digest
// and the alias/Nuxt loaders cannot diverge. Otherwise the generated inputs
// are read once for this tree without caching across builds. A working tree,
// and a snapshot that names no generated config, come back unchanged.
func committedAliasTree(tree manifestTree) committedAliasReading {
	src, ok := tree.(sourceManifestTree)
	if !ok || src.src == nil {
		reading, _ := tree.(tsalias.Tree)
		return committedAliasReading{tree: reading}
	}
	inputs := src.generated
	if inputs == nil {
		read := tsalias.ReadGeneratedInputs(src.repoDir(), src)
		inputs = &read
	}
	if len(inputs.Reads) == 0 {
		return committedAliasReading{tree: src, generated: inputs}
	}
	return committedAliasReading{tree: tsalias.Overlay(src, inputs.Reads), generated: inputs}
}
