package gitstate

import (
	"bytes"
	"context"
	"errors"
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
	return headFilesMatch(gitDir, commonDir, last.HeadRef, last.HeadCommit)
}

// ConfirmsPinnedHead checks a previously sampled Git result, not a discovery
// request. The caller must independently verify the checkout and marker pair.
// A direct ref plus its immutable commit identifies the same tree only without
// object replacement. Unknown layouts fall back to fresh Git samples.
func (m FamilyMarker) ConfirmsPinnedHead(ref, commit string) bool {
	if !isOID(commit) || isZeroOID(commit) || m.GitDir == "" || m.CommonDir == "" {
		return false
	}
	for _, key := range discoveryEnv {
		if _, set := os.LookupEnv(key); set {
			return false
		}
	}
	if _, set := os.LookupEnv("GIT_REPLACE_REF_BASE"); set ||
		configRedirectsDiscovery(filepath.Join(m.CommonDir, "config")) ||
		configRedirectsDiscovery(filepath.Join(m.GitDir, "config.worktree")) {
		return false
	}
	for _, name := range [...]string{"reftable", "refs/replace"} {
		if _, err := os.Lstat(filepath.Join(m.CommonDir, name)); !errors.Is(err, fs.ErrNotExist) {
			return false
		}
	}
	packed, err := readWorktreeMarkerBytes(filepath.Join(m.CommonDir, "packed-refs"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) || bytes.Contains(packed, []byte(" refs/replace/")) {
		return false
	}
	return headFilesMatch(m.GitDir, m.CommonDir, ref, commit)
}

func headFilesMatch(gitDir, commonDir, headRef, commit string) bool {
	headPath := filepath.Join(gitDir, "HEAD")
	wantHead := commit
	if headRef != "" {
		ref := headRef
		local := filepath.FromSlash(ref)
		if _, err := os.Lstat(filepath.Join(commonDir, "reftable")); !errors.Is(err, fs.ErrNotExist) {
			return false
		}
		if !strings.HasPrefix(ref, "refs/heads/") || strings.ContainsAny(ref, "\\:") ||
			!filepath.IsLocal(local) || filepath.ToSlash(filepath.Clean(local)) != ref {
			return false
		}
		wantHead = "ref: " + ref
	}
	for range 2 {
		if marker := readWorktreeMarker(headPath); marker != wantHead {
			return false
		}
		if headRef != "" && routeBranchOID(commonDir, headRef) != commit {
			return false
		}
	}
	return true
}

// routeBranchOID prefers the loose ref. A missing loose ref can be packed;
// readWorktreeMarkerBytes bounds the packed lookup just like a HEAD lookup.
func routeBranchOID(commonDir, ref string) string {
	raw, err := readWorktreeMarkerBytes(filepath.Join(commonDir, filepath.FromSlash(ref)))
	if err == nil {
		return strings.TrimSpace(string(raw))
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	raw, err = readWorktreeMarkerBytes(filepath.Join(commonDir, "packed-refs"))
	if err != nil {
		return ""
	}
	return routePackedRefOID(string(raw), ref)
}

func routePackedRefOID(contents, ref string) string {
	var result string
	previousOIDLength := 0
	for line := range strings.SplitSeq(strings.TrimSuffix(contents, "\n"), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if strings.HasPrefix(line, "#") {
			previousOIDLength = 0
			continue
		}
		if peeled, ok := strings.CutPrefix(line, "^"); ok {
			if len(peeled) != previousOIDLength || !isOID(peeled) || isZeroOID(peeled) {
				return ""
			}
			previousOIDLength = 0
			continue
		}
		oid, name, ok := strings.Cut(line, " ")
		if !ok || !isOID(oid) || isZeroOID(oid) || !strings.HasPrefix(name, "refs/") ||
			len(name) == len("refs/") || strings.ContainsAny(name, " \t\r\x00") {
			return ""
		}
		previousOIDLength = len(oid)
		if name == ref {
			if result != "" {
				return ""
			}
			result = oid
		}
	}
	return result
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
