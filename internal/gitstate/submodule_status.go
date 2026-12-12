package gitstate

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Submodules in a dirty sample.
//
// The superproject's status reports an initialized submodule as one opaque
// gitlink record ("1 .M S.M. 160000 ..."), and that is all a sample used to
// say about it. A working-tree layer is built from the sample's entries, so an
// edit inside a submodule — or a submodule checked out at another commit than
// the one HEAD pins — never reached the graph, and the fingerprint (which
// hashes only reported paths) did not even move when such a file changed.
//
// expandSubmoduleStatus closes that gap at the status level. For every
// initialized submodule the superproject reports, it appends porcelain-v2
// records for the submodule's own differing files, spelled with the
// submodule's path as a prefix and with their HEAD columns taken from the
// commit the SUPERPROJECT's HEAD pins — the commit the committed layers below
// a working-tree layer were built from. Everything downstream (entry parsing,
// HEAD-equality, content hashing, the status fence) then treats them as the
// ordinary file records they describe, and the opaque gitlink record itself is
// kept unchanged. Each expanded submodule's records follow a header record
// (submoduleStatusHeader) that parsers skip; its presence also tells the
// content fingerprint to take the git fence, because change stamps do not
// cover a submodule's own HEAD.
//
// Only directories that are repositories are expanded, and only through git
// status: there is still no filesystem traversal, and an uninitialized
// submodule or a plain nested directory stays opaque. A submodule that cannot
// be expanded (its pinned commit is not available locally, a git error) also
// stays opaque, which is exactly the behavior before expansion existed.

// submoduleStatusHeader opens the records appended for one submodule:
// "# gortex.submodule <path>". It is a header record, so parseStatusZ and
// parseBranchStatusZ skip it.
const submoduleStatusHeader = "# gortex.submodule "

// maxSubmoduleStatusDepth bounds nested submodule expansion.
const maxSubmoduleStatusDepth = 8

// statusHasExpandedSubmodules reports whether status carries records appended
// by expandSubmoduleStatus.
func statusHasExpandedSubmodules(status []byte) bool {
	return bytes.Contains(status, []byte("\x00"+submoduleStatusHeader)) || bytes.HasPrefix(status, []byte(submoduleStatusHeader))
}

// expandSubmoduleStatus returns status with the records of every expandable
// submodule appended. Only cancellation is an error; any other failure leaves
// that submodule opaque.
func (s *DirtySampler) expandSubmoduleStatus(ctx context.Context, status []byte) ([]byte, error) {
	links := statusGitlinks(status)
	if len(links) == 0 {
		return status, nil
	}
	out := slices.Clone(status)
	for _, link := range links {
		records, err := s.submoduleRecords(ctx, link.path, filepath.Join(s.root, filepath.FromSlash(link.path)), link.committed, 1)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			continue
		}
		if len(records) == 0 {
			continue
		}
		out = appendStatusRecord(out, submoduleStatusHeader+link.path)
		for _, rec := range records {
			out = appendStatusRecord(out, rec)
		}
	}
	return out, nil
}

func appendStatusRecord(out []byte, rec string) []byte {
	out = append(out, rec...)
	return append(out, 0)
}

type statusGitlink struct {
	path string
	// committed is the commit HEAD pins at path, empty when HEAD holds no
	// gitlink there.
	committed string
}

// statusGitlinks lists the submodule records of a porcelain-v2 stream, with
// the commit HEAD pins for each.
func statusGitlinks(status []byte) []statusGitlink {
	var links []statusGitlink
	chunks := bytes.Split(status, []byte{0})
	for i := 0; i < len(chunks); i++ {
		rec := string(chunks[i])
		switch {
		case strings.HasPrefix(rec, "1 "):
			fields, p, ok := splitRecord(rec, 8)
			if !ok || !isSubmoduleField(fields[2]) {
				continue
			}
			links = append(links, statusGitlink{path: p, committed: pinnedCommit(fields[3], fields[6])})
		case strings.HasPrefix(rec, "2 "):
			i++ // the source path chunk; a renamed submodule stays opaque
		case strings.HasPrefix(rec, submoduleStatusHeader):
			// Already expanded (a fence re-reads the raw status, never this).
			return nil
		}
	}
	return links
}

// pinnedCommit is the commit a HEAD-side gitlink column pins, or empty when
// that side holds no gitlink.
func pinnedCommit(mode, oid string) string {
	if mode != "160000" || !isOID(oid) || isZeroOID(oid) {
		return ""
	}
	return oid
}

type treeFile struct{ mode, oid string }

// submoduleRecords returns the records describing how the submodule checked
// out at dir differs from the commit committed (empty: from nothing), with
// paths prefixed by prefix.
func (s *DirtySampler) submoduleRecords(ctx context.Context, prefix, dir, committed string, depth int) ([]string, error) {
	if depth > maxSubmoduleStatusDepth || !isRepositoryDir(dir) {
		return nil, nil
	}
	if err := s.yieldToUrgent(ctx); err != nil {
		return nil, err
	}
	status, err := s.run(ctx, dir, "--no-optional-locks", "status", "--porcelain=v2", "--branch", "-z",
		"--untracked-files=all", "--no-renames", "--ignore-submodules=none")
	if err != nil {
		return nil, err
	}
	_, head, err := parseBranchStatusZ(status)
	if err != nil {
		return nil, err
	}
	// When the submodule is checked out at the pinned commit, its own status
	// is already relative to it. Otherwise every HEAD column is re-based onto
	// the pinned commit, and the paths the two commits differ by are added.
	rebase := committed != head
	var pinned, checkedOut map[string]treeFile
	if rebase {
		if pinned, err = s.submoduleTreeFiles(ctx, dir, committed); err != nil {
			return nil, err
		}
		if checkedOut, err = s.submoduleTreeFiles(ctx, dir, head); err != nil {
			return nil, err
		}
	}
	zero := strings.Repeat("0", len(firstNonEmpty(committed, head, strings.Repeat("0", 40))))
	var records []string
	seen := map[string]bool{}
	chunks := bytes.Split(status, []byte{0})
	for _, chunk := range chunks {
		rec := string(chunk)
		switch {
		case strings.HasPrefix(rec, "1 "):
			fields, p, ok := splitRecord(rec, 8)
			if !ok {
				continue
			}
			seen[p] = true
			nestedPinned := pinnedCommit(fields[3], fields[6])
			if rebase {
				base, held := pinned[p]
				fields[3], fields[6] = absentMode, zero
				nestedPinned = ""
				if held {
					fields[3], fields[6] = base.mode, base.oid
					nestedPinned = pinnedCommit(base.mode, base.oid)
				}
			}
			records = append(records, strings.Join(fields, " ")+" "+joinStatusPath(prefix, p))
			if isSubmoduleField(fields[2]) {
				nested, err := s.submoduleRecords(ctx, joinStatusPath(prefix, p), filepath.Join(dir, filepath.FromSlash(p)), nestedPinned, depth+1)
				if err != nil {
					return nil, err
				}
				records = append(records, nested...)
			}
		case strings.HasPrefix(rec, "u "):
			fields, p, ok := splitRecord(rec, 10)
			if ok {
				seen[p] = true
				records = append(records, strings.Join(fields, " ")+" "+joinStatusPath(prefix, p))
			}
		case strings.HasPrefix(rec, "? "):
			p := rec[2:]
			seen[p] = true
			records = append(records, "? "+joinStatusPath(prefix, p))
		}
	}
	if !rebase {
		return records, nil
	}
	// Paths the pinned and checked-out commits differ by that the
	// submodule's own status (relative to its HEAD) did not report.
	var paths []string
	for p := range pinned {
		paths = append(paths, p)
	}
	for p := range checkedOut {
		if _, ok := pinned[p]; !ok {
			paths = append(paths, p)
		}
	}
	slices.Sort(paths)
	for _, p := range paths {
		if seen[p] {
			continue
		}
		base, inBase := pinned[p]
		cur, inCur := checkedOut[p]
		if inBase && inCur && base == cur {
			continue
		}
		xy, sub := "M.", "N..."
		mH, hH, mI, hI := absentMode, zero, absentMode, zero
		if inBase {
			mH, hH = base.mode, base.oid
		}
		if inCur {
			mI, hI = cur.mode, cur.oid
		}
		switch {
		case !inBase:
			xy = "A."
		case !inCur:
			xy = "D."
		}
		if mH == "160000" || mI == "160000" {
			sub = "S..."
		}
		records = append(records, strings.Join([]string{"1", xy, sub, mH, mI, mI, hH, hI}, " ")+" "+joinStatusPath(prefix, p))
		if mI == "160000" {
			// A nested submodule the two commits pin differently: expand it
			// against the commit the pinned side records.
			nested, err := s.submoduleRecords(ctx, joinStatusPath(prefix, p), filepath.Join(dir, filepath.FromSlash(p)), pinnedCommit(mH, hH), depth+1)
			if err != nil {
				return nil, err
			}
			records = append(records, nested...)
		}
	}
	return records, nil
}

// submoduleTreeFiles lists commit's tree in the submodule at dir; an empty
// commit lists nothing. A commit the submodule does not hold is an error,
// which leaves the submodule opaque.
func (s *DirtySampler) submoduleTreeFiles(ctx context.Context, dir, commit string) (map[string]treeFile, error) {
	files := map[string]treeFile{}
	if commit == "" {
		return files, nil
	}
	if err := s.yieldToUrgent(ctx); err != nil {
		return nil, err
	}
	out, err := s.run(ctx, dir, "ls-tree", "-r", "-z", "--full-tree", commit+"^{tree}")
	if err != nil {
		return nil, err
	}
	for _, rec := range bytes.Split(out, []byte{0}) {
		meta, p, ok := bytes.Cut(rec, []byte{'\t'})
		if !ok {
			continue
		}
		fields := strings.Fields(string(meta))
		if len(fields) != 3 {
			continue
		}
		files[string(p)] = treeFile{mode: fields[0], oid: fields[2]}
	}
	return files, nil
}

// isRepositoryDir reports whether dir is the root of a checked-out
// repository: it holds a .git directory or gitdir file.
func isRepositoryDir(dir string) bool {
	_, err := os.Lstat(filepath.Join(dir, ".git"))
	return err == nil
}

func joinStatusPath(prefix, p string) string {
	if prefix == "" {
		return p
	}
	return prefix + "/" + p
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
