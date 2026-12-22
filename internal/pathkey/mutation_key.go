package pathkey

import "path/filepath"

// MutationKey returns the one identity under which every writer and reader of
// a source file agrees on that file: the mutation path lock, the pending
// projection of the bytes a tool just wrote, and the watcher events that
// follow the write.
//
// A tool request names a file in the caller's spelling (/tmp/repo/a.go, a
// symlinked workspace, a case variant on a case-insensitive volume) while the
// watcher reports the root's spelling (/private/tmp/repo/a.go). A lexical key
// gives each spelling its own lock, so two edits of one file can interleave
// and one of them is lost. MutationKey resolves symlinks in the parent
// directory, keeping a missing suffix as written, then folds the result like
// IdentityKey. The leaf itself is never followed: writing a symlinked file
// replaces the link, so the link and its target are distinct files.
func MutationKey(path string) string {
	key, _ := mutationKey(path, "", nil)
	return key
}

// MutationKeyAndRoot resolves path's key and returns the resolved root only
// when the key's parent resolution used exactly that input and succeeded.
// An empty second result means the caller must resolve the root separately.
func MutationKeyAndRoot(path, root string) (key, resolvedRoot string) {
	return mutationKey(path, root, nil)
}

// MutationKeyBatch shares physical parent resolution for one selection pass.
// A caller must Validate before accepting any result selected using the batch.
// It must not be reused across requests or successive selection attempts.
type MutationKeyBatch struct {
	parents map[string]mutationParent
}

type mutationParent struct {
	canonical string
	reused    bool
}

// Key returns the ordinary mutation key using this batch's parent resolution.
func (b *MutationKeyBatch) Key(path string) string {
	key, _ := mutationKey(path, "", b)
	return key
}

// Validate rechecks any parent whose earlier resolution was used more than
// once. No file-version, ownership, or symlink confinement check is replaced.
func (b *MutationKeyBatch) Validate() bool {
	for dir, parent := range b.parents {
		if parent.reused && CanonicalPath(dir) != parent.canonical {
			return false
		}
	}
	return true
}

func mutationKey(path, root string, batch *MutationKeyBatch) (key, resolvedRoot string) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return IdentityKey(path), ""
	}
	dir, leaf := filepath.Split(filepath.Clean(abs))
	if leaf == "" {
		return IdentityKey(CanonicalPath(abs)), ""
	}
	if batch == nil {
		parent, resolvedRoot := canonicalPath(dir, root)
		return IdentityKey(filepath.Join(parent, leaf)), resolvedRoot
	}
	parent, ok := batch.parents[dir]
	if ok {
		if !parent.reused {
			parent.reused = true
			batch.parents[dir] = parent
		}
	} else {
		if batch.parents == nil {
			batch.parents = make(map[string]mutationParent)
		}
		parent.canonical = CanonicalPath(dir)
		batch.parents[dir] = parent
	}
	return IdentityKey(filepath.Join(parent.canonical, leaf)), ""
}
