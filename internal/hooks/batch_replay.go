package hooks

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"math/bits"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/zzet/gortex/internal/gitstate"
)

const batchFileBytes = 4 << 20

type batchVerifier struct {
	root    *os.Root
	items   []any
	version string
	work    int // shared budget for file reads, fragment expansion and splice copies
	masks   int // decoded mask bytes remaining across the entire proof
	lookup  *hookRepoLookup
}

// Resolve directory aliases such as macOS /tmp, but keep the final component
// intact: verify must Lstat the actual leaf, not follow a symlink it names.
func batchPhysicalPath(path string) string {
	if !filepath.IsAbs(path) || len(path) > 4096 {
		return ""
	}
	dir, name := filepath.Split(path)
	physical, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return ""
	}
	return filepath.Join(physical, name)
}

func (v *batchVerifier) matchesPath(target, path string) bool {
	if target == "" || len(target) > 4096 {
		return false
	}
	if filepath.IsAbs(target) {
		return target == path || batchPhysicalPath(target) == path
	}
	if !filepath.IsLocal(target) {
		return false
	}
	if candidate := filepath.Join(v.root.Name(), target); candidate == path || batchPhysicalPath(candidate) == path {
		return true
	}
	// A graph prefix is not necessarily the checkout's basename. Only strip
	// the prefix belonging to this file's tracked repository or Git family.
	if v.lookup == nil {
		v.lookup = newHookRepoLookup()
	}
	repo, root := v.lookup.resolve(path)
	if root == "" {
		return false
	}
	target = filepath.ToSlash(filepath.Clean(target))
	if repo.Prefix != "" {
		target = strings.TrimPrefix(target, repo.Prefix+"/")
	}
	candidate := filepath.Join(root, target)
	return candidate == path || batchPhysicalPath(candidate) == path
}

// Resolve the exact old and new request bytes. A repeated edit index must be
// a replace_all on the same target, not a second application of a symbol edit.
func (v *batchVerifier) fragments(index int, path string, repeated bool) (old, next string, ok bool) {
	if index < 0 || index >= len(v.items) {
		return "", "", false
	}
	m, _ := v.items[index].(map[string]any)
	op, target := m["op"], mapString(m, "path")
	var hasOld, hasNext bool
	switch {
	case target != "" && (op == nil || op == "edit_file"):
		if repeated && m["replace_all"] != true {
			return "", "", false
		}
		old, hasOld = m["old_string"].(string)
		next, hasNext = m["new_string"].(string)
	case !repeated && (op == nil || op == "edit_symbol"):
		var symbol string
		target, symbol, _ = strings.Cut(mapString(m, "id"), "::")
		if symbol == "" {
			return "", "", false
		}
		old, hasOld = m["old_source"].(string)
		next, hasNext = m["new_source"].(string)
	}
	return old, next, hasOld && hasNext && v.matchesPath(target, path)
}

func batchDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (v *batchVerifier) verify(f batchProofFile) []verifiedSplice {
	path := f.Path
	if len(f.BeforeSHA256) != 64 || len(f.AfterSHA256) != 64 || f.BeforeSHA256 == f.AfterSHA256 ||
		len(path) > 4096 {
		return nil
	}
	rel, err := filepath.Rel(v.root.Name(), path)
	if err != nil || !filepath.IsLocal(rel) {
		return nil
	}
	if root, ok := gitstate.CheckoutMarkerRoot(filepath.Dir(path)); ok && root != v.root.Name() {
		return nil
	}
	info, err := v.root.Lstat(rel)
	if err != nil || !info.Mode().IsRegular() || info.Size() > batchFileBytes || info.Size() > int64(v.work) {
		return nil
	}
	file, err := v.root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) || opened.Size() != info.Size() {
		return nil
	}
	v.work -= int(info.Size())
	image := make([]byte, info.Size())
	if _, err := io.ReadFull(file, image); err != nil || batchDigest(image) != f.AfterSHA256 {
		return nil
	}
	edits := make([]verifiedSplice, len(f.Replacements))
	later := len(v.items)
	for i := len(f.Replacements) - 1; i >= 0; i-- {
		r := f.Replacements[i]
		if r.Index == nil || r.Offset == nil || r.Inserted == nil || *r.Index > later {
			return nil
		}
		at, inserted := *r.Offset, *r.Inserted
		if at < 0 || at > len(image) || inserted < 0 || inserted > len(image)-at {
			return nil
		}
		old, next, ok := v.fragments(*r.Index, path, *r.Index == later)
		if !ok || (*r.Index == later && at+inserted > edits[i+1].Offset) {
			return nil
		}
		later = *r.Index
		v.work -= len(old) + len(next)
		if v.work < 0 || len(old) > batchFileBytes || len(next) > batchFileBytes {
			return nil
		}
		if r.EOL != "" || r.Mask != nil {
			old, next, ok = v.normalize(r, old, next)
		}
		if !ok || len(next) != inserted || string(image[at:at+inserted]) != next || len(image)-inserted+len(old) > batchFileBytes {
			return nil
		}
		edits[i] = verifiedSplice{Offset: at, Removed: len(old), Inserted: inserted}
		if len(old) == inserted {
			copy(image[at:], old)
		} else {
			v.work -= len(image) - at - inserted
			if v.work < 0 {
				return nil
			}
			image = slices.Replace(image, at, at+inserted, []byte(old)...)
		}
	}
	if batchDigest(image) != f.BeforeSHA256 {
		return nil
	}
	current, err := v.root.Lstat(rel)
	if err != nil || !os.SameFile(info, current) || info.Size() != current.Size() || !info.ModTime().Equal(current.ModTime()) {
		return nil
	}
	return edits
}

// Normalization strips just one CR before each LF. A mixed mask records old
// endings least-significant bit first; ties in the removed span insert LF.
func (v *batchVerifier) normalize(r batchReplacement, old, next string) (string, string, bool) {
	n := strings.Count(old, "\n")
	if v.version != "v2" || n == 0 || (r.Mask != nil) != (r.EOL == "mixed") {
		return "", "", false
	}
	old = strings.ReplaceAll(old, "\r\n", "\n")
	next = strings.ReplaceAll(next, "\r\n", "\n")
	crlf := 0
	switch r.EOL {
	case "lf":
	case "crlf":
		crlf = n
		old = strings.ReplaceAll(old, "\n", "\r\n")
	case "mixed":
		size := (n + 7) / 8
		v.masks -= size
		if v.masks < 0 || base64.StdEncoding.EncodedLen(size) != len(*r.Mask) {
			return "", "", false
		}
		mask, err := base64.StdEncoding.Strict().DecodeString(*r.Mask)
		if err != nil || len(mask) != size || mask[size-1]>>((n-1)%8+1) != 0 {
			return "", "", false
		}
		for _, b := range mask {
			crlf += bits.OnesCount8(b)
		}
		if crlf == 0 || crlf == n {
			return "", "", false
		}
		var restored strings.Builder
		restored.Grow(len(old) + crlf)
		for i := 0; i < n; i++ {
			line, rest, _ := strings.Cut(old, "\n")
			restored.WriteString(line)
			if mask[i/8]&(1<<(i%8)) != 0 {
				restored.WriteByte('\r')
			}
			restored.WriteByte('\n')
			old = rest
		}
		restored.WriteString(old)
		old = restored.String()
	default:
		return "", "", false
	}
	if crlf > n-crlf {
		next = strings.ReplaceAll(next, "\n", "\r\n")
	}
	return old, next, true
}
