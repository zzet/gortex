package gitstate

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// HeadEvidence is the change identity of the files that decide what a
// checkout's HEAD resolves to (the worktree's HEAD, the loose ref it names,
// packed-refs), read without running git. A caller that must refuse work when
// HEAD moves between two instants captures it at the first and asks Unchanged
// at the second; any write to those files — a branch switch, a commit, a ref
// rewrite — reads as changed.
type HeadEvidence struct {
	e headEvidence
}

// CaptureHeadEvidence stats the HEAD-deciding files now. It is best effort:
// a layout it cannot read (a reftable store, an unreadable .git) yields
// evidence whose Usable is false and which never confirms.
func (s *DirtySampler) CaptureHeadEvidence() HeadEvidence {
	if s == nil || s.root == "" {
		return HeadEvidence{}
	}
	return HeadEvidence{e: s.captureHeadEvidence()}
}

// Usable reports whether the evidence can confirm anything.
func (h HeadEvidence) Usable() bool { return h.e.ok }

// Unchanged reports whether every HEAD-deciding file still has the identity
// captured. Unusable evidence is never unchanged.
func (h HeadEvidence) Unchanged() bool { return h.e.unchanged() }

// ObservedRouteBehind reports evidence that a published fingerprint no longer
// describes the working tree. A sampled fingerprint includes the HEAD tree
// and the dirty bytes. If it still matches, the sampled HEAD files can show
// that another checkout or commit has happened before the next Git sample.
// It never takes a sample or waits for the sampling lease.
func (s *DirtySampler) ObservedRouteBehind(fingerprint string) bool {
	if s == nil || fingerprint == "" {
		return false
	}
	s.mu.Lock()
	last, head := s.last, s.lastHead
	s.mu.Unlock()
	if last.Fingerprint == "" {
		return false
	}
	if last.Fingerprint != fingerprint {
		return true
	}
	if head.ok {
		return !head.unchanged()
	}
	return !s.routeHeadMatches(last)
}

// routeHeadMatches checks HEAD and the sampled branch in the files backend. An
// unreadable or moving marker cannot establish that the route is current.
func (s *DirtySampler) routeHeadMatches(last DirtySnapshot) bool {
	if !isOID(last.HeadCommit) || isZeroOID(last.HeadCommit) {
		return false
	}
	gitDir, commonDir, ok := s.gitDirs()
	if !ok {
		return false
	}
	return headFilesMatch(gitDir, commonDir, last.HeadRef, last.HeadCommit, false)
}

// HeadPinAllowed rules out unstamped changes to Git's interpretation of a
// commit. It is not a HEAD proof: callers must also confirm the pinned ref
// and either scan packed-refs or hold its unchanged, previously checked stamp.
func (m FamilyMarker) HeadPinAllowed() bool {
	if m.GitDir == "" || m.CommonDir == "" {
		return false
	}
	for _, key := range discoveryEnv {
		if _, set := os.LookupEnv(key); set {
			return false
		}
	}
	if _, set := os.LookupEnv("GIT_REPLACE_REF_BASE"); set {
		return false
	}
	if _, set := os.LookupEnv("GIT_NO_REPLACE_OBJECTS"); set {
		return false
	}
	return noReplacementDirs(m.CommonDir) &&
		!configRedirectsDiscovery(filepath.Join(m.CommonDir, "config")) &&
		!configRedirectsDiscovery(filepath.Join(m.GitDir, "config.worktree"))
}

func noReplacementDirs(commonDir string) bool {
	for _, name := range [...]string{"refs/replace", "reftable"} {
		if _, err := os.Lstat(filepath.Join(commonDir, name)); !errors.Is(err, fs.ErrNotExist) {
			return false
		}
	}
	return true
}

// ConfirmsPinnedHead checks a previously sampled Git result, not a discovery
// request. The caller must independently verify the checkout and marker pair.
// A direct ref plus its immutable commit identifies the same tree only without
// object replacement. Unknown layouts fall back to fresh Git samples.
func (m FamilyMarker) ConfirmsPinnedHead(ref, commit string) bool {
	if (len(commit) != 40 && len(commit) != 64) || !isOID(commit) || isZeroOID(commit) || !m.HeadPinAllowed() {
		return false
	}
	return headFilesMatch(m.GitDir, m.CommonDir, ref, commit, true)
}

// Bracket one packed-refs scan with the small markers. A loose ref wins, but
// a pinned tree also needs to rule out replacements, even for detached HEAD.
// Route observations alone don't need that extra scan.
func headFilesMatch(gitDir, commonDir, headRef, commit string, pinned bool) bool {
	headPath := filepath.Join(gitDir, "HEAD")
	wantHead := commit
	var loosePath string
	if headRef != "" {
		local := filepath.FromSlash(headRef)
		if !strings.HasPrefix(headRef, "refs/heads/") || !validPackedRefName([]byte(headRef)) ||
			!filepath.IsLocal(local) || filepath.ToSlash(filepath.Clean(local)) != headRef {
			return false
		}
		wantHead = "ref: " + headRef
		loosePath = filepath.Join(commonDir, local)
	}
	checkMarkers := func() (needPacked, ok bool) {
		if readWorktreeMarker(headPath) != wantHead {
			return false, false
		}
		if !pinned && loosePath != "" {
			if _, err := os.Lstat(filepath.Join(commonDir, "reftable")); !errors.Is(err, fs.ErrNotExist) {
				return false, false
			}
		}
		if loosePath == "" {
			return false, true
		}
		raw, err := readWorktreeMarkerBytes(loosePath)
		if errors.Is(err, fs.ErrNotExist) {
			return true, true
		}
		return false, err == nil && string(bytes.TrimSpace(raw)) == commit
	}
	needPacked, ok := checkMarkers()
	if !ok {
		return false
	}
	if pinned || needPacked {
		oid, ok := packedHeadOID(filepath.Join(commonDir, "packed-refs"), headRef, len(commit), pinned)
		if !ok || needPacked && oid != commit {
			return false
		}
	}
	again, ok := checkMarkers()
	return ok && again == needPacked && (!pinned || noReplacementDirs(commonDir))
}

// Read-side route observations keep the small-marker budget. Only a pinned
// batch fence can stream a larger file. Git rewrites packed-refs by rename,
// so also verify that the name still refers to the bytes we read.
func packedHeadOID(path, ref string, oidSize int, pinned bool) (string, bool) {
	named, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", true
	}
	if err != nil || !named.Mode().IsRegular() || !pinned && named.Size() > maxWorktreeMarkerBytes {
		return "", false
	}
	file, err := openIdentityFile(path)
	if err != nil {
		return "", false
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(opened, named) || dirtyVersion(opened) != dirtyVersion(named) {
		return "", false
	}
	limited := &io.LimitedReader{R: file, N: opened.Size()}
	reader := bufio.NewReaderSize(limited, int(min(limited.N, maxWorktreeMarkerBytes)))
	oid, ok := routePackedRefOID(reader, ref, oidSize, pinned)
	if !ok || limited.N != 0 {
		return "", false
	}
	current, err := os.Lstat(path)
	return oid, err == nil && os.SameFile(opened, current) && dirtyVersion(opened) == dirtyVersion(current)
}

// ReadSlice bounds individual records and borrows the reader's buffer. Even
// after finding ref, a duplicate, a replacement or a broken tail can veto it.
func routePackedRefOID(reader *bufio.Reader, ref string, oidSize int, pinned bool) (string, bool) {
	var result string
	var canPeel bool
	for {
		line, err := reader.ReadSlice('\n')
		if err == io.EOF {
			return result, len(line) == 0
		}
		if err != nil {
			return "", false
		}
		line = bytes.TrimSuffix(line[:len(line)-1], []byte("\r"))
		if bytes.HasPrefix(line, []byte("#")) {
			if pinned && bytes.Contains(line, []byte(" refs/replace/")) {
				return "", false
			}
			canPeel = false
			continue
		}
		if peeled, ok := bytes.CutPrefix(line, []byte("^")); ok {
			if !canPeel || !validPackedOID(peeled, oidSize) {
				return "", false
			}
			canPeel = false
			continue
		}
		oid, name, ok := bytes.Cut(line, []byte(" "))
		if !ok || !validPackedOID(oid, oidSize) || !validPackedRefName(name) ||
			pinned && bytes.HasPrefix(name, []byte("refs/replace/")) {
			return "", false
		}
		canPeel = true
		if string(name) == ref {
			if result != "" {
				return "", false
			}
			result = string(oid)
		}
	}
}

func validPackedOID(oid []byte, size int) bool {
	if len(oid) != size {
		return false
	}
	var nonzero bool
	for _, b := range oid {
		if (b < '0' || b > '9') && (b < 'a' || b > 'f') {
			return false
		}
		nonzero = nonzero || b != '0'
	}
	return nonzero
}

func validPackedRefName(name []byte) bool {
	if !bytes.HasPrefix(name, []byte("refs/")) || name[len(name)-1] == '.' ||
		bytes.Contains(name, []byte("..")) || bytes.Contains(name, []byte("@{")) {
		return false
	}
	for part := range bytes.SplitSeq(name[len("refs/"):], []byte("/")) {
		if len(part) == 0 || part[0] == '.' || bytes.HasSuffix(part, []byte(".lock")) {
			return false
		}
		for _, b := range part {
			if b <= ' ' || b == 0x7f || strings.IndexByte(refRejectedBytes, b) >= 0 {
				return false
			}
		}
	}
	return true
}

// headFileDetached reads the worktree's HEAD file without running git:
// detached is true when it holds an object id, false when it is a symbolic
// ref; known is false when the file cannot be read or holds neither (a
// reftable store, an unreadable .git), and the caller then asks git.
func (s *DirtySampler) headFileDetached() (detached, known bool) {
	gitDir, _, ok := s.gitDirs()
	if !ok {
		return false, false
	}
	raw, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	if err != nil {
		return false, false
	}
	head := strings.TrimSpace(string(raw))
	if strings.HasPrefix(head, "ref: ") {
		return false, true
	}
	if isOID(head) && !isZeroOID(head) {
		return true, true
	}
	return false, false
}

// Hold takes the sampling lease without sampling, as a background holder, and
// returns its release. A caller that must keep samples out for a moment uses
// it; so do tests that need a held lease.
func (s *DirtySampler) Hold(ctx context.Context) (func(), error) {
	return s.acquire(ctx)
}

// UrgentWaiting reports how many urgent samples are waiting for the lease.
func (s *DirtySampler) UrgentWaiting() int {
	if s == nil {
		return 0
	}
	return int(s.urgentWaiting.Load())
}
