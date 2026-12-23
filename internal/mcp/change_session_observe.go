package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/pathkey"
)

// What a change record compares: the working copy it is bound to, and
// observations of that copy taken at different times. An observation names
// content by digest, so it can prove that a file did or did not change
// without keeping any of it.

// changeMaxPaths is how many changed paths an observation may hold.
const changeMaxPaths = 4096

// changeBinding is the working copy a record belongs to. Every field is
// compared again on each use.
type changeBinding struct {
	Workspace   string `json:"workspace,omitempty"`
	RepoPrefix  string `json:"repo,omitempty"`
	Root        string `json:"root"`
	RootID      string `json:"root_id,omitempty"`
	GitDir      string `json:"git_dir"`
	GitDirID    string `json:"git_dir_id,omitempty"`
	CommonDir   string `json:"common_dir"`
	CheckoutID  string `json:"checkout_id,omitempty"`
	Incarnation string `json:"incarnation,omitempty"`
}

// bindChange resolves the one working copy a request selects.
func (s *Server) bindChange(ctx context.Context, repo string) (changeBinding, error) {
	var b changeBinding
	if s == nil || s.graph == nil {
		return b, errors.New("the server is not fully initialised")
	}
	noCopy := func(message string) error {
		return &changeError{changeNoWorkingCopy, message, "select a working checkout"}
	}
	if requestReadsCommittedTree(ctx) {
		return b, noCopy("a change record needs a working copy, and this view reads a committed tree")
	}
	snapshot, _ := overlayRequestSnapshotFromContext(ctx)
	if OverlayViewFromContext(ctx) != nil || snapshot != nil && len(snapshot.files) > 0 {
		return b, &changeError{changeNoWorkingCopy,
			"unsaved editor buffers would be mixed with a diff of the files on disk", "save or drop the buffers"}
	}
	req := mcp.CallToolRequest{}
	if repo != "" {
		req.Params.Arguments = map[string]any{"repo": repo}
	}
	target, err := s.resolveDetectTarget(ctx, req)
	if err != nil {
		return b, &changeError{changeInvalid, err.Error(), "name one repository of this session"}
	}
	if err := s.checkEmbeddedDiffRoot(ctx, target.root); err != nil {
		return b, err
	}
	root, err := filepath.Abs(target.root)
	if err != nil {
		return b, err
	}
	if view := requestViewPathRoot(ctx); view.root != "" && !pathkey.SamePathIdentity(view.root, root) {
		return b, noCopy("the selected view reads another working copy than the selected repository")
	}
	b.Workspace, _, _ = s.sessionScope(ctx)
	b.RepoPrefix, b.Root = target.prefix, root
	if b.GitDir, b.CommonDir, err = gitstate.ResolveFamilyDirs(ctx, root); err != nil {
		if _, rootErr := analysis.GitDiffRoot(ctx, root); rootErr != nil {
			err = rootErr
		}
		return b, err
	}
	b.RootID, b.GitDirID = directoryIdentity(root), directoryIdentity(b.GitDir)
	if control := checkoutControlFromContext(ctx); control != nil && control.CheckoutScoped {
		b.CheckoutID, b.Incarnation = control.Checkout.CheckoutID, control.Checkout.Incarnation
	}
	return b, nil
}

func directoryIdentity(dir string) string {
	f, err := os.Open(dir)
	if err != nil {
		return ""
	}
	defer f.Close()
	return gitstate.OpenDirectoryIdentity(f)
}

// rebindChange proves that the request still may read, and still selects, the
// working copy a record was made for. It reveals nothing about the record.
func (s *Server) rebindChange(ctx context.Context, b changeBinding) error {
	if err := s.repoPrefixInSessionScope(ctx, b.RepoPrefix, "the record's repository"); err != nil {
		return &changeError{changeOutOfScope, "this session may no longer read the record's repository", "discard the record"}
	}
	repo := b.RepoPrefix
	if b.CheckoutID != "" {
		repo = "" // the request's own view has to select the checkout
	}
	now, err := s.bindChange(ctx, repo)
	if err != nil {
		return err
	}
	same := now.Workspace == b.Workspace && now.RepoPrefix == b.RepoPrefix &&
		pathkey.SamePathIdentity(now.Root, b.Root) && pathkey.SamePathIdentity(now.GitDir, b.GitDir) &&
		pathkey.SamePathIdentity(now.CommonDir, b.CommonDir) && now.CheckoutID == b.CheckoutID
	if !same {
		return &changeError{changeWrongCheckout, "this call selects another checkout than the record's",
			"repeat it with the view and repository the record was created with"}
	}
	if now.Incarnation != b.Incarnation || now.RootID != b.RootID || now.GitDirID != b.GitDirID {
		return &changeError{changeWrongCheckout, "the record's checkout was replaced by another one at the same path",
			"discard the record and validate the edits on disk"}
	}
	return nil
}

const changeAbsent = "absent"

// changePath is what an observation knows about one changed path.
type changePath struct {
	// Status is git's letter for the change, or "?" for an untracked file.
	Status string `json:"s"`
	// Content identifies the selected version: a digest of the bytes on disk,
	// the staged or committed object, or changeAbsent. Empty when Gap says why
	// it could not be read.
	Content string `json:"c,omitempty"`
	Gap     string `json:"g,omitempty"`
	// Base is the object the diff compares against, empty when there is none.
	Base string `json:"b,omitempty"`
}

// changeObservation is one scope's changed paths at one moment.
type changeObservation struct {
	Scope string `json:"scope"`
	Head  string `json:"head"`
	Base  string `json:"base,omitempty"` // the merge base of a compare scope
	// Truncated means there are more untracked files than Paths lists.
	Truncated bool                  `json:"truncated,omitempty"`
	Paths     map[string]changePath `json:"paths"`
	Digest    string                `json:"digest"`
}

// proven reports whether equal digests prove equal content.
func (o *changeObservation) proven() bool {
	if o.Truncated {
		return false
	}
	for _, p := range o.Paths {
		if p.Gap != "" {
			return false
		}
	}
	return true
}

// unproven names what keeps an observation from being proven.
func (o *changeObservation) unproven() string {
	var reasons []string
	if o.Truncated {
		reasons = append(reasons, "there are too many untracked files")
	}
	for _, path := range o.sortedPaths() {
		if gap := o.Paths[path].Gap; gap != "" {
			reasons = append(reasons, path+" ("+gap+")")
		}
	}
	return strings.Join(capStrings(reasons, 8), ", ")
}

func (o *changeObservation) sortedPaths() []string {
	paths := make([]string, 0, len(o.Paths))
	for path := range o.Paths {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	return paths
}

// observeChange reads one scope of the bound working copy. The diff it returns
// carries files and hunks only. The digest covers both sides of the comparison
// but not git's status letters: staging a file leaves scope all as it was.
func (s *Server) observeChange(ctx context.Context, budget *detectBudget, b changeBinding, scope, baseRef string) (*changeObservation, *analysis.DiffResult, error) {
	head, base, err := analysis.GitDiffEndpoints(ctx, b.Root, scope, baseRef)
	if err != nil {
		return nil, nil, err
	}
	if scope == "compare" {
		// The merge base is resolved: a ref moving from here on changes nothing.
		baseRef = base
	}
	entries, err := analysis.GitDiffEntries(ctx, b.Root, scope, baseRef)
	if err != nil {
		return nil, nil, err
	}
	diff, err := s.detectGitDiff(ctx, budget, detectTarget{root: b.Root, prefix: b.RepoPrefix}, scope, baseRef)
	if err != nil {
		return nil, nil, err
	}
	// Count before reading, so that a refusal does not first read every file.
	// Entries and untracked files can name the same path.
	distinct := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		distinct[e.Path] = struct{}{}
	}
	for _, fc := range diff.FileChanges {
		if fc.Untracked {
			distinct[fc.Path] = struct{}{}
		}
	}
	if len(distinct) > changeMaxPaths {
		return nil, nil, &changeError{changeLimit,
			fmt.Sprintf("%d changed paths are more than the %d a change record holds", len(distinct), changeMaxPaths),
			"use change.detect, or commit part of the work first"}
	}
	obs := &changeObservation{Scope: scope, Head: head, Base: base, Truncated: diff.UntrackedTruncated,
		Paths: make(map[string]changePath, len(distinct))}
	onDisk := scope == "all" || scope == "unstaged"
	for _, e := range entries {
		p := changePath{Status: string(e.Status)}
		if strings.Trim(e.OldOID, "0") != "" && strings.HasPrefix(e.OldMode, "100") {
			p.Base = e.OldOID
		}
		switch {
		case !e.Portable():
			p.Gap = "the path cannot be named portably"
		case e.OldMode == analysis.GitGitlinkMode || e.NewMode == analysis.GitGitlinkMode:
			p.Gap = "submodule content is not compared"
		case e.Status == 'U' || obs.Paths[e.Path].Status == "U":
			p.Status, p.Gap = "U", "the file has unresolved merge conflicts"
		case onDisk:
			p.Content, p.Gap = diskContent(ctx, b.Root, e.Path)
		case e.Status == 'D':
			p.Content = changeAbsent
		default:
			p.Content = e.NewMode + ":" + e.NewOID
		}
		obs.Paths[e.Path] = p
	}
	for _, fc := range diff.FileChanges {
		if fc.Untracked {
			p := changePath{Status: "?"}
			p.Content, p.Gap = diskContent(ctx, b.Root, fc.Path)
			obs.Paths[fc.Path] = p
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00%t\x00", scope, head, base, obs.Truncated)
	for _, path := range obs.sortedPaths() {
		p := obs.Paths[path]
		fmt.Fprintf(h, "%s\x00%s\x00%s\x00%s\x00", path, p.Base, p.Content, p.Gap)
	}
	obs.Digest = hex.EncodeToString(h.Sum(nil))
	return obs, diff, nil
}

// changeMaxFileBytes is the largest file or blob read whole.
const changeMaxFileBytes = 16 << 20

// diskContentProbe sees every path diskContent is asked about. Tests use it.
var diskContentProbe func(rel string)

// diskContent identifies the working file at rel, or says why it cannot. A file
// over changeMaxFileBytes is identified by size and modification time, which is
// also what git goes by: a gap would let one large artifact block every record.
// A rewrite of such a file to the same size within the file system's time
// resolution is therefore not noticed.
func diskContent(ctx context.Context, root, rel string) (content, gap string) {
	if diskContentProbe != nil {
		diskContentProbe(rel)
	}
	path := filepath.Join(root, filepath.FromSlash(rel))
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
		return changeAbsent, ""
	case err != nil:
		return "", "the file cannot be read"
	case info.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(path)
		if err != nil {
			return "", "the link cannot be read"
		}
		sum := sha256.Sum256([]byte(target))
		return "link:" + hex.EncodeToString(sum[:]), ""
	case !info.Mode().IsRegular():
		return "", "not a regular file"
	}
	if info.Size() > changeMaxFileBytes {
		content = fmt.Sprintf("large:%d:%d", info.Size(), info.ModTime().UnixNano())
	} else {
		f, err := openRegularFile(path)
		if err != nil {
			return "", "the file cannot be read"
		}
		defer f.Close()
		h := sha256.New()
		n, err := io.Copy(h, io.LimitReader(contextReader{ctx, f}, changeMaxFileBytes+1))
		if err != nil {
			return "", "the file cannot be read"
		}
		if n > changeMaxFileBytes {
			return "", "the file grew while it was read"
		}
		content = "file:" + hex.EncodeToString(h.Sum(nil))
	}
	if info.Mode().Perm()&0o111 != 0 {
		content += "+x"
	}
	return content, ""
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

// Classes of a path since a planned change began.
const (
	changeClassPreExisting = "pre_existing" // was already changed and has not changed since
	changeClassNew         = "new"          // had no change at begin
	changeClassMixed       = "mixed"        // was already changed and changed again
	changeClassRestored    = "restored"     // was changed and is back to the compared version
	changeClassRemoved     = "removed"      // was an untracked file and is gone
	changeClassUnresolved  = "unresolved"   // its content could not be compared
)

// changeFile is one changed path in a report.
type changeFile struct {
	Path         string `json:"path"`
	PreviousPath string `json:"previous_path,omitempty"`
	Kind         string `json:"change_kind"`
	Untracked    bool   `json:"untracked,omitempty"`
	Class        string `json:"class,omitempty"` // planned changes only
	Plan         string `json:"plan,omitempty"`  // planned changes only
	Note         string `json:"note,omitempty"`
}

// changeFiles lists an observation's paths. With a baseline each is classified
// by what happened to it since, and paths that left the diff are listed too.
func changeFiles(ctx context.Context, root string, baseline, now *changeObservation, diff *analysis.DiffResult) []changeFile {
	kinds := make(map[string]analysis.FileChange, len(diff.FileChanges))
	for _, fc := range diff.FileChanges {
		kinds[fc.Path] = fc
	}
	var files []changeFile
	for _, path := range now.sortedPaths() {
		p := now.Paths[path]
		f := changeFile{Path: path, Untracked: p.Status == "?", Note: p.Gap}
		if fc, ok := kinds[path]; ok {
			f.Kind, f.PreviousPath = string(fc.Kind), fc.PreviousPath
		} else {
			switch p.Status {
			case "A":
				f.Kind = string(analysis.FileAdded)
			case "D":
				f.Kind = string(analysis.FileDeleted)
			default:
				f.Kind = string(analysis.FileModified)
			}
		}
		if baseline != nil {
			was, dirty := baseline.Paths[path]
			switch {
			case p.Gap != "" || was.Gap != "":
				f.Class = changeClassUnresolved
			case !dirty:
				f.Class = changeClassNew
			case was.Content == p.Content:
				f.Class = changeClassPreExisting
			default:
				f.Class = changeClassMixed
			}
		}
		files = append(files, f)
	}
	if baseline == nil {
		return files
	}
	for _, path := range baseline.sortedPaths() {
		if _, listed := now.Paths[path]; listed {
			continue
		}
		was := baseline.Paths[path]
		f := changeFile{Path: path, Kind: string(analysis.FileModified)}
		content, gap := diskContent(ctx, root, path)
		switch {
		case gap != "" || was.Gap != "":
			f.Class, f.Note = changeClassUnresolved, gap
		case content == was.Content:
			// Git stopped reporting it, for example because it is ignored now.
			f.Class = changeClassPreExisting
		case was.Status == "?" && content == changeAbsent:
			f.Class, f.Kind = changeClassRemoved, string(analysis.FileDeleted)
		default:
			f.Class = changeClassRestored
		}
		files = append(files, f)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files
}

// narrowChange keeps the part of diff that happened since the baseline. A file
// that was already dirty is covered whole: the diff no longer separates the
// lines that were there from the ones edited since.
func narrowChange(files []changeFile, diff *analysis.DiffResult) *analysis.DiffResult {
	inDiff := make(map[string]bool, len(diff.FileChanges))
	for _, fc := range diff.FileChanges {
		inDiff[fc.Path] = true
		inDiff[fc.PreviousPath] = true
	}
	keep := make(map[string]bool, len(files))
	var whole []analysis.FileChange
	for _, f := range files {
		if f.Class == changeClassPreExisting {
			continue
		}
		keep[f.Path] = true
		if f.Class != changeClassNew || !inDiff[f.Path] {
			whole = append(whole, analysis.FileChange{Path: f.Path, Kind: analysis.FileChangeKind(f.Kind), Untracked: f.Untracked})
		}
	}
	return diff.Narrow(keep, whole)
}

// changeVersions sorts an observation's paths by what the graph holds of them.
type changeVersions struct {
	current    map[string]bool // the graph holds the selected content, or nothing of a deleted file
	pending    []string        // the graph holds another version
	unverified []string        // cannot be told; see reasons
	skipped    int             // files the index does not hold, such as documents it does not parse
	reasons    []string
}

// changeGraphVersions proves, path by path, that reader answers for the
// selected content. The graph follows the working files, so a scope that
// selects staged or committed content also needs the files to match it.
func (s *Server) changeGraphVersions(ctx context.Context, reader graph.Reader, b changeBinding, obs *changeObservation) changeVersions {
	v := changeVersions{current: make(map[string]bool, len(obs.Paths))}
	unverified := func(path, reason string) {
		v.unverified = append(v.unverified, path)
		if !slices.Contains(v.reasons, reason) {
			v.reasons = append(v.reasons, reason)
		}
	}
	type present struct {
		path, content string
		key           graph.ConstantFileKey
	}
	var files []present
	keys := make([]graph.ConstantFileKey, 0, len(obs.Paths))
	for _, path := range obs.sortedPaths() {
		p := obs.Paths[path]
		if p.Gap != "" {
			unverified(path, p.Gap)
			continue
		}
		key := graph.ConstantFileKey{RepoPrefix: b.RepoPrefix, FilePath: analysis.GraphKey(b.RepoPrefix, path, analysis.RepoRelativePath)}
		files = append(files, present{path, p.Content, key})
		keys = append(keys, key)
	}
	rows, known := readSelectedReviewFileVersions(ctx, fileVersionReader(reader), keys)
	for _, f := range files {
		if ctx.Err() != nil {
			unverified(f.path, "the check ran out of time")
			continue
		}
		indexed := len(reader.GetFileNodes(f.key.FilePath)) > 0
		abs := filepath.Join(b.Root, filepath.FromSlash(f.path))
		info, err := os.Lstat(abs)
		if f.content == changeAbsent {
			switch {
			case err == nil:
				unverified(f.path, "the working copy differs from the selected content")
			case indexed:
				v.pending = append(v.pending, f.path)
			default:
				v.current[f.path] = true
			}
			continue
		}
		if err != nil {
			unverified(f.path, "the working copy differs from the selected content")
			continue
		}
		if !info.Mode().IsRegular() || info.Size() > changeMaxFileBytes {
			if indexed {
				unverified(f.path, "the file is too large to compare, or not a plain file")
			} else {
				v.skipped++
			}
			continue
		}
		raw, err := readRegularFile(abs)
		if err != nil {
			unverified(f.path, "the file cannot be read")
			continue
		}
		if mode, oid, staged := strings.Cut(f.content, ":"); staged && strings.HasPrefix(mode, "1") {
			if !gitBlobMatchesRaw(raw, oid) {
				unverified(f.path, "the working copy differs from the selected content")
				continue
			}
		} else if sum := sha256.Sum256(raw); strings.TrimSuffix(f.content, "+x") != "file:"+hex.EncodeToString(sum[:]) {
			unverified(f.path, "the file changed while it was checked")
			continue
		}
		owner, _, rel, _ := s.fileMetaTarget(ctx, f.key.FilePath)
		if !indexed && (owner == nil && !isCodeExt(f.path) || owner != nil && !owner.IndexesFile(b.Root, rel, raw)) {
			v.skipped++
			continue
		}
		if !known {
			unverified(f.path, "the graph does not record file versions")
			continue
		}
		if _, _, ok := matchFileMetaWithCRLF(rows, f.key, owner, rel, f.key.FilePath, raw); !ok {
			v.pending = append(v.pending, f.path)
			continue
		}
		v.current[f.path] = true
	}
	return v
}
