// Package pathguard confines filesystem paths to a repository root.
//
// A symbolic link inside an indexed repository can point anywhere on the
// host filesystem. Any code that admits a file into the indexed corpus —
// or that later re-reads one of those files to serve its content — must
// refuse a link whose real target escapes the repository. Otherwise the
// repository boundary stops being a security boundary: a link committed
// as `pwn.go -> /home/user/.ssh/id_rsa` is indexed like ordinary source
// and its content is served verbatim by any tool that reads the corpus.
//
// The two halves of that rule are deliberately separate:
//
//   - Admission (the indexer walk) keeps escaping links out of the corpus
//     in the first place, so every downstream reader inherits the fix.
//   - Read time (each content sink) re-checks, so a corpus built by some
//     other path — an older on-disk index, a caller that assembles its own
//     file list — still cannot serve out-of-repo bytes.
//
// Confinement is always relative to the ONE root that owns the file, never
// to the union of every tracked root: repo A must not read repo B's files
// through a link, even when both are indexed by the same daemon.
package pathguard

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/zzet/gortex/internal/pathkey"
)

// WithinRoot reports whether path lies at or beneath root. The comparison
// is purely lexical, so a caller that cares about symlinks must resolve
// both sides first — see ResolveRoot and SymlinkEscapes.
//
// An empty root confines nothing and always reports true: a caller with no
// known root has no boundary to enforce, and refusing everything there
// would break unindexed / control-client paths that never had one.
func WithinRoot(path, root string) bool {
	if root == "" {
		return true
	}
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	// Only a leading ".." component escapes. A sibling directory whose name
	// merely starts with dots ("..config") stays inside, so the check tests
	// for a whole component rather than a string prefix.
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// ResolveRoot returns root with symlinks evaluated, so containment tests
// compare like with like. Repository roots routinely sit under symlinked
// prefixes (macOS /tmp -> /private/tmp, /var -> /private/var, a symlinked
// checkout), and without this an in-repo file would appear to escape its
// own root. Falls back to the lexical clean when root cannot be resolved.
func ResolveRoot(root string) string {
	if root == "" {
		return ""
	}
	if resolved, err := pathkey.EvalSymlinks(root); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(root)
}

// SymlinkEscapes reports whether path is a link (see IsLink) whose real target
// resolves outside root. A regular file is never an escape, and that fast
// path costs a single Lstat — the root is resolved only for the rare entry
// that actually is a link, which keeps this affordable on a walk that
// visits every file in a large repository.
//
// A link that cannot be resolved at all (broken, or a resolution loop) is
// reported as an escape: it can serve no legitimate content, and refusing
// it is strictly safer than guessing where it points.
func SymlinkEscapes(path, root string) bool {
	if !isLinkPath(path) {
		return false
	}
	return linkTargetEscapes(path, ResolveRoot(root))
}

// EscapesResolvedRoot is SymlinkEscapes for a caller that has already paid
// for ResolveRoot once and is testing many paths under that same root.
func EscapesResolvedRoot(path, resolvedRoot string) bool {
	if !isLinkPath(path) {
		return false
	}
	return linkTargetEscapes(path, resolvedRoot)
}

// RealPathEscapes reports whether path's real location lies outside root, with
// every link along the path resolved — an intermediate directory as well as
// the final component. SymlinkEscapes inspects only the final component, which
// is enough for a walk that never descends through a link but not for a reader
// handed a stored path long after the tree was walked.
//
// A link that cannot be resolved (broken, a resolution loop) is reported as an
// escape, and so is a missing path. Some volumes fail link resolution for
// plain existing paths (certain ramdisks, container and network mounts); a
// path that exists and has no link at or below the root is then judged by its
// spelling instead of being refused, so such a repository keeps working.
//
// Most paths are spelled under root with no link below it. Those are inside
// wherever root itself really is, so one Lstat per component below root answers
// them, and neither path nor root is resolved. Nothing is remembered between
// calls. The shortcut needs clean spellings: in "link/../x" the ".." may be
// taken from the link's target, which only resolution follows.
func RealPathEscapes(path, root string) bool {
	if path == filepath.Clean(path) && root == filepath.Clean(root) && plainWithin(path, root) {
		return false
	}
	return resolvedPathEscapes(path, root)
}

// resolvedPathEscapes is RealPathEscapes with path and root both resolved.
func resolvedPathEscapes(path, root string) bool {
	resolved := ResolveRoot(root)
	real, err := resolveLinks(path)
	if err != nil {
		return !plainWithin(path, filepath.Clean(root)) && !plainWithin(path, resolved)
	}
	return realOutside(real, resolved)
}

// Confiner answers RealPathEscapes for many paths under one root without
// re-resolving shared prefixes: the root is resolved once, each directory at
// most once, and a regular file then costs a single Lstat. A scan over every
// file of a large repository stays close to the leaf-only SymlinkEscapes cost
// while still catching a directory that was replaced by a link after the
// tree was walked. A missing final component is judged by its directory —
// there is nothing behind it to read. A Confiner caches directory resolution,
// so make one per scan rather than keeping it, and do not share it between
// goroutines.
type Confiner struct {
	rawRoot  string            // the caller's spelling, cleaned
	root     string            // ResolveRoot spelling
	realRoot string            // root through any junction; "" if unresolvable
	dirs     map[string]string // directory -> real location; "" = unresolvable
}

// NewConfiner returns a Confiner for root. An empty root confines nothing.
func NewConfiner(root string) *Confiner {
	c := &Confiner{root: ResolveRoot(root), dirs: make(map[string]string)}
	if c.root != "" {
		c.rawRoot = filepath.Clean(root)
		if real, err := resolveLinks(c.root); err == nil {
			c.realRoot = real
		}
	}
	return c
}

// Escapes reports whether path's real location lies outside the root.
func (c *Confiner) Escapes(path string) bool {
	escapes, _ := c.check(path, false)
	return escapes
}

// EscapesWithAlias also reports whether the path used an alias below the root.
// An unresolved path may use an alias even though it cannot be read safely.
func (c *Confiner) EscapesWithAlias(path string) (escapes, aliased bool) {
	return c.check(path, true)
}

func (c *Confiner) check(path string, observeAlias bool) (escapes, aliased bool) {
	if c == nil || c.root == "" {
		return false, false
	}
	path = filepath.Clean(path)
	dir := filepath.Dir(path)
	realDir, ok := c.dirs[dir]
	if !ok {
		if resolved, err := resolveLinks(dir); err == nil {
			realDir = resolved
		} else if plainWithin(dir, c.rawRoot) || plainWithin(dir, c.root) {
			// Resolution failed for a directory with no link in it (see
			// RealPathEscapes): its spelling is its location.
			realDir = dir
		}
		c.dirs[dir] = realDir
	}
	if realDir == "" {
		return true, observeAlias
	}
	if observeAlias && realDir != dir {
		// The checkout root can itself have a resolved spelling. Only an
		// extra redirect below it makes the admitted path a dependency.
		rel, err := filepath.Rel(c.rawRoot, dir)
		aliased = err != nil || (realDir != filepath.Join(c.root, rel) &&
			(c.realRoot == "" || realDir != filepath.Join(c.realRoot, rel)))
	}
	real := filepath.Join(realDir, filepath.Base(path))
	if info, err := os.Lstat(path); err == nil && IsLink(path, info) {
		aliased = observeAlias
		resolved, err := resolveLinks(path)
		if err != nil {
			return true, aliased
		}
		real = resolved
	}
	if WithinRoot(real, c.root) || WithinRoot(real, c.rawRoot) {
		return false, aliased
	}
	return c.realRoot == "" || !WithinRoot(real, c.realRoot), aliased
}

// IsLink reports whether info, the os.Lstat result for path, is a link the
// operating system follows: a symbolic link or a Windows directory junction.
// Go reports a junction as ModeIrregular rather than ModeSymlink, so checking
// for ModeSymlink alone mistakes one for an ordinary entry.
func IsLink(path string, info os.FileInfo) bool {
	return info.Mode()&os.ModeSymlink != 0 || isJunction(path, info)
}

// EvalLinks is filepath.EvalSymlinks for confinement checks. On Windows it also
// follows directory junctions, which filepath.EvalSymlinks returns unchanged at
// the end of a path and fails on anywhere else. A path with no junction in it
// resolves exactly as filepath.EvalSymlinks would resolve it.
func EvalLinks(path string) (string, error) {
	return evalLinks(path)
}

func isLinkPath(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && IsLink(path, info)
}

func linkTargetEscapes(path, resolvedRoot string) bool {
	real, err := resolveLinks(path)
	if err != nil {
		return true
	}
	return realOutside(real, resolvedRoot)
}

// resolveLinks is EvalLinks; tests replace it to simulate a volume on which
// link resolution fails.
var resolveLinks = EvalLinks

// realOutside reports whether a fully resolved path lies outside resolvedRoot.
func realOutside(real, resolvedRoot string) bool {
	if WithinRoot(real, resolvedRoot) {
		return false
	}
	// ResolveRoot keeps a junction in the root's own spelling, because its other
	// callers compare it with paths spelled by filepath.EvalSymlinks. real has
	// been through any such junction, so compare again with the root's real
	// location before calling this an escape.
	root, err := resolveLinks(resolvedRoot)
	return err != nil || !WithinRoot(real, root)
}

// plainWithin reports whether path is spelled inside root and every component
// from path up to (not including) root exists and is not a link. With no link
// below the root, the spelling is the location, also on a volume where link
// resolution fails. A missing component, or any link, is
// not plain — those stay judged by resolution, and fail closed.
func plainWithin(path, root string) bool {
	if root == "" {
		return false
	}
	path, root = filepath.Clean(path), filepath.Clean(root)
	if !WithinRoot(path, root) {
		return false
	}
	for cur := path; cur != root; {
		info, err := os.Lstat(cur)
		if err != nil || IsLink(cur, info) {
			return false
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return false
		}
		cur = parent
	}
	return true
}
