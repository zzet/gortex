package indexer

import (
	"context"
	"path/filepath"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/pathkey"
)

// A source refresh must not fall back to a legacy metadata call which cannot
// carry its cancellation/deadline. Unsupported readers leave matching unknown;
// the caller may use its existing bounded physical projection path instead.
type fileMetaPathContextReader interface {
	FileMetasByPathsContext(context.Context, string, []string) (map[string]graph.FileMetaRow, error)
}

// IndexedContentMatchesContext checks recorded spans without outliving the
// source refresh's original cancellation or deadline.
func (idx *Indexer) IndexedContentMatchesContext(ctx context.Context, relPath string, src []byte) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	reader, ok := idx.graph.(fileMetaPathContextReader)
	if !ok {
		return false, nil
	}
	relPath = pathkey.Normalize(filepath.ToSlash(relPath))
	graphPath := idx.prefixPath(relPath)
	rows, err := reader.FileMetasByPathsContext(ctx, idx.repoPrefix, []string{graphPath})
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err != nil {
		return false, nil // Preserve "canonical content unknown" on ordinary metadata errors.
	}
	row, ok := rows[graphPath]
	if !ok || row.ContentHash == "" {
		return false, nil
	}
	src = idx.transforms.run(relPath, src)
	matches := len(src) == row.Size && contentHashForSource(src) == row.ContentHash
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return matches, nil
}

// IndexedSource returns src, a file's bytes on disk, as the index records them:
// after the transforms that run before parsing, such as dropping a byte order
// mark. A stored content hash and size describe these bytes.
func (idx *Indexer) IndexedSource(relPath string, src []byte) []byte {
	return idx.transforms.run(pathkey.Normalize(filepath.ToSlash(relPath)), src)
}

// IndexedContentMatches reports whether src, bytes the caller already read
// for the repo-relative relPath, are the content the index last recorded for
// that file, so the spans of the file's stored nodes describe src exactly. It
// compares the persisted content identity (size and BLAKE3 over the
// transformed bytes) and answers false whenever the backend cannot tell.
func (idx *Indexer) IndexedContentMatches(relPath string, src []byte) bool {
	reader, ok := idx.graph.(graph.FileMetaPathReader)
	if !ok {
		return false
	}
	relPath = pathkey.Normalize(filepath.ToSlash(relPath))
	graphPath := idx.prefixPath(relPath)
	rows, err := reader.FileMetasByPaths(idx.repoPrefix, []string{graphPath})
	if err != nil {
		return false
	}
	row, ok := rows[graphPath]
	if !ok || row.ContentHash == "" {
		return false
	}
	src = idx.transforms.run(relPath, src)
	return len(src) == row.Size && contentHashForSource(src) == row.ContentHash
}

func (idx *Indexer) detectLanguageFromBytes(path string, raw []byte) (string, bool) {
	if idx == nil {
		return "", false
	}
	if idx.registry != nil {
		if lang, ok := idx.registry.DetectLanguageContent(path, raw); ok {
			return lang, true
		}
	}
	if idx.transforms != nil {
		if lang := idx.transforms.languageFor(path); lang != "" {
			return lang, true
		}
	}
	return "", false
}

// HasDisallowedTransform reports whether any non-coordinate-safe transform
// (anything other than built-in BOM strip or UTF-16 decode) matches the file.
// Strictly lexical: never probes disk or spawns external commands.
func (idx *Indexer) HasDisallowedTransform(relPath, graphPath string) bool {
	if idx == nil || idx.transforms == nil {
		return false
	}
	normRel := pathkey.Normalize(filepath.ToSlash(relPath))
	for _, t := range idx.transforms.transforms {
		switch t.(type) {
		case bomStripTransform, utf16DecodeTransform:
			continue
		}
		if t.matches(graphPath) || t.matches(normRel) {
			return true
		}
	}
	return false
}

// IsFlatExcluded reports whether relPath under root matches the indexer's flat
// exclusion rules (strictly lexical: never probes disk).
func (idx *Indexer) IsFlatExcluded(root, relPath string) bool {
	abs, ok := absWithinRoot(root, relPath)
	return ok && idx != nil && (pathExclusionRules{flat: idx.excludeMatcher()}).match(abs, root, false)
}

// CoordinateSafeContentIdentity returns the persisted (ContentHash, Size) for
// raw bytes only when no arbitrary command transform matches the file. Strictly
// byte-driven: never probes disk or spawns external commands.
func (idx *Indexer) CoordinateSafeContentIdentity(relPath, graphPath string, raw []byte) (string, int, bool) {
	if idx != nil && idx.transforms != nil {
		if idx.HasDisallowedTransform(relPath, graphPath) {
			return "", 0, false
		}
		normRel := pathkey.Normalize(filepath.ToSlash(relPath))
		raw = idx.transforms.run(normRel, raw)
	}
	return contentHashForSource(raw), len(raw), true
}

// IndexesFile reports whether the indexer would admit and parse relPath under
// root with bytes raw using strictly lexical/byte-driven rules (flat exclusions,
// language detection from bytes, size cap, and content admission — no per-folder
// ignore reads or nested-checkout filesystem probes). When exclusion depends on
// unread per-folder ignore files, callers conservatively treat the file as
// indexable (fail-closed into unverified_files rather than probing disk).
func (idx *Indexer) IndexesFile(root, relPath string, raw []byte) bool {
	if idx == nil || idx.registry == nil || root == "" {
		return false
	}
	abs, ok := absWithinRoot(root, relPath)
	if !ok {
		return false
	}
	if (pathExclusionRules{flat: idx.excludeMatcher()}).match(abs, root, false) {
		return false
	}
	lang, ok := idx.detectLanguageFromBytes(abs, raw)
	if !ok {
		return false
	}
	if maxSize := idx.config.MaxFileSize; maxSize > 0 && int64(len(raw)) > maxSize {
		return false
	}
	if _, skip := idx.newContentAdmissionGate().skip(lang, int64(len(raw))); skip {
		return false
	}
	ext, _ := idx.registry.GetByLanguage(lang)
	return ext != nil
}
