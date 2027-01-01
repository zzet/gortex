package indexer

import (
	"sync"

	"github.com/zzet/gortex/internal/parser/tsalias"
)

// committedAliasReading is one committed tree with the gitignored generated
// configs the main checkout supplies laid over it, read once.
type committedAliasReading struct {
	tree      tsalias.Tree
	generated *tsalias.GeneratedInputs
}

// generatedAliasReads keeps one read per content source. A committed build
// loads aliases and Nuxt bindings separately, and both must see the bytes
// that were hashed; a second read could observe a file that changed between
// them. The key is the source's own identity, which names the checkout and
// the tree.
var generatedAliasReads = struct {
	mu sync.Mutex
	m  map[string]*tsalias.GeneratedInputs
}{m: map[string]*tsalias.GeneratedInputs{}}

// committedAliasTree returns the tree the alias loaders read for a committed
// build. A working tree, and a snapshot that names no generated config, come
// back unchanged.
func committedAliasTree(tree manifestTree) committedAliasReading {
	src, ok := tree.(sourceManifestTree)
	if !ok || src.src == nil {
		reading, _ := tree.(tsalias.Tree)
		return committedAliasReading{tree: reading}
	}
	key := src.src.Identity()
	generatedAliasReads.mu.Lock()
	inputs := generatedAliasReads.m[key]
	if inputs == nil {
		read := tsalias.ReadGeneratedInputs(src.repoDir(), src)
		inputs = &read
		if key != "" {
			generatedAliasReads.m[key] = inputs
		}
	}
	generatedAliasReads.mu.Unlock()
	if len(inputs.Reads) == 0 {
		return committedAliasReading{tree: src, generated: inputs}
	}
	return committedAliasReading{tree: tsalias.Overlay(src, inputs.Reads), generated: inputs}
}

// forgetGeneratedAliasReads drops the cached reads a test planted, so one
// test's checkout cannot answer another's.
func forgetGeneratedAliasReads() {
	generatedAliasReads.mu.Lock()
	generatedAliasReads.m = map[string]*tsalias.GeneratedInputs{}
	generatedAliasReads.mu.Unlock()
}
