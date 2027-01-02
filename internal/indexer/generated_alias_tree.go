package indexer

import (
	"context"
	"sync"

	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/parser/tsalias"
)

type generatedSpecKey struct {
	repoDir string
	treeOID string
}

const maxGeneratedSpecCacheEntries = 1024

var (
	generatedSpecCacheMu sync.RWMutex
	generatedSpecCache   = make(map[generatedSpecKey]tsalias.GeneratedInputSpec)
)

// generatedInputSpec returns the static list of candidate generated config
// paths named by the immutable treeOID for repoDir, caching only the candidate
// paths (never git ignore status or live file bytes). The second return value
// is false when the tree could not be opened or the arguments are invalid.
func generatedInputSpec(ctx context.Context, repoDir, treeOID string) (tsalias.GeneratedInputSpec, bool) {
	if repoDir == "" || !validGitOID(treeOID) {
		return tsalias.GeneratedInputSpec{}, false
	}
	key := generatedSpecKey{repoDir: repoDir, treeOID: treeOID}
	generatedSpecCacheMu.RLock()
	spec, ok := generatedSpecCache[key]
	generatedSpecCacheMu.RUnlock()
	if ok {
		return spec, true
	}
	src, err := source.NewGitTreeSource(ctx, repoDir, treeOID)
	if err != nil {
		return tsalias.GeneratedInputSpec{}, false
	}
	defer src.Close() //nolint:errcheck // the source is read-only; a close failure cannot lose work
	spec = tsalias.ReadGeneratedInputSpec(repoDir, sourceManifestTree{rootPath: repoDir, src: src})
	generatedSpecCacheMu.Lock()
	if len(generatedSpecCache) >= maxGeneratedSpecCacheEntries {
		clear(generatedSpecCache)
	}
	generatedSpecCache[key] = spec
	generatedSpecCacheMu.Unlock()
	return spec, true
}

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
