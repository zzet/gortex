package lsp

import (
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // git's object ids, not a security primitive on their own
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/gitcmd"
)

// ErrUntrustedBuild is returned when a language server that runs the indexed
// project's build code would start in, or open a document under, a workspace
// whose build files are not the committed ones, and the operator has not
// trusted that server's build.
var ErrUntrustedBuild = errors.New("lsp: language server not used: the workspace's build files are not committed")

// A build file is trusted when its bytes are the ones committed at HEAD: the
// operator chose to index that repository, and SECURITY.md accepts that
// indexing a trusted repository runs its build code. A build file that is
// untracked, ignored, staged-only or modified is not — anything with write
// access to the tree, an agent session included, could have put it there —
// so a server that would evaluate it is neither started nor given documents.
//
// The check covers two sets of files. The build files in every directory
// from the document up to the workspace root are checked on each call, so a
// file written a moment ago is caught. The build files anywhere else in the
// workspace (a nested package another one depends on by path) come from a
// git listing refreshed every buildTrustSnapshotTTL. Every verdict is cached
// by the file's identity, size and modification time, so the common case —
// nothing changed — costs a stat per file.

const (
	// buildTrustSnapshotTTL bounds how long the workspace-wide build file
	// listing is reused before git is asked again.
	buildTrustSnapshotTTL = 30 * time.Second
	// buildTrustNegativeTTL bounds how long a "not committed" verdict on an
	// unchanged file is reused, so committing it is noticed without a
	// restart.
	buildTrustNegativeTTL = 10 * time.Second
	// buildTrustGitTimeout bounds one git call of the check.
	buildTrustGitTimeout = 10 * time.Second
	// buildFileReadLimit bounds the bytes hashed per build file; a larger
	// one is treated as not committed.
	buildFileReadLimit = 16 << 20
)

// buildGateSpec returns the registry spec whose build trust rules apply to
// this provider, or nil when none do: the provider's own spec when it carries
// build files or runs project source, and for a provider built without a
// spec (or one that launches sourcekit-lsp through another name) the rules
// of the registry server that serves its languages.
func (p *Provider) buildGateSpec() *ServerSpec {
	if p.spec != nil && gatesBuild(p.spec) {
		return p.spec
	}
	if isSourceKitServer(p.specName(), p.command, p.args) {
		return SpecByName(sourceKitServerName)
	}
	if p.spec != nil {
		return nil
	}
	for _, lang := range p.languages {
		for i := range Servers {
			if gatesBuild(&Servers[i]) && slices.Contains(Servers[i].Languages, lang) {
				return &Servers[i]
			}
		}
	}
	return nil
}

// gatesBuild reports whether spec carries build trust rules.
func gatesBuild(spec *ServerSpec) bool {
	return spec != nil && spec.TrustBuildEnv != "" && (len(spec.BuildFiles) > 0 || spec.RunsProjectSource)
}

// buildTrustRefusal decides whether the server may start in root (absPath
// empty) or open absPath under root. It returns the reason and true when the
// server runs the project's build, the operator has not trusted it, and
// either the server runs project source or a build file is not committed.
func (p *Provider) buildTrustRefusal(root, absPath string) (string, bool) {
	spec := p.buildGateSpec()
	if spec == nil || trustsBuild(spec) || strings.TrimSpace(root) == "" {
		return "", false
	}
	if spec.RunsProjectSource {
		reason := fmt.Sprintf("%s skipped: loading the project runs its source code; set %s=1 in the daemon environment to allow it for trusted repositories",
			spec.Name, spec.TrustBuildEnv)
		p.warnBuildTrustRefusal(spec.Name, root, reason)
		return reason, true
	}
	rel := untrustedBuildFile(root, absPath, spec.BuildFiles)
	if rel == "" {
		return "", false
	}
	reason := fmt.Sprintf("%s skipped: build file %s is not committed or differs from HEAD, and %s would run it; commit it, or set %s=1 in the daemon environment to allow it for trusted repositories",
		spec.Name, rel, spec.Name, spec.TrustBuildEnv)
	p.warnBuildTrustRefusal(spec.Name, root, reason)
	return reason, true
}

// buildTrustWarned remembers the (server, root, reason) triples already
// logged, so a refusal is logged once rather than per document.
var buildTrustWarned sync.Map

func (p *Provider) warnBuildTrustRefusal(server, root, reason string) {
	if p.logger == nil {
		return
	}
	if _, seen := buildTrustWarned.LoadOrStore(server+"\x00"+root+"\x00"+reason, struct{}{}); seen {
		return
	}
	p.logger.Warn("lsp: language server not used, workspace build files are not committed",
		zap.String("server", server),
		zap.String("workspace", root),
		zap.String("reason", reason))
}

// untrustedBuildFile returns the root-relative slash path of the first build
// file matching patterns that is not the committed version — on absPath's
// directory chain up to root (only root when absPath is empty), or anywhere
// in the workspace's git listing — or "" when every one is committed.
func untrustedBuildFile(root, absPath string, patterns []string) string {
	root = filepath.Clean(root)
	// A start loads the whole workspace, so its listing is taken fresh; a
	// document open reuses one up to buildTrustSnapshotTTL old.
	maxAge := buildTrustSnapshotTTL
	if absPath == "" {
		maxAge = 0
	}
	snap := buildTrust.snapshot(root, patterns, maxAge)
	dir := root
	if absPath != "" {
		dir = filepath.Dir(filepath.Clean(absPath))
	}
	for _, f := range chainBuildFiles(root, dir, patterns) {
		var trusted bool
		if oid, known := snap.headOIDs[f]; known {
			trusted = buildTrust.fileTrusted(f, oid, nil)
		} else {
			// Not in the listing (new, ignored, or in a nested repository):
			// ask that file's repository, unless a verdict is cached.
			trusted = buildTrust.fileTrusted(f, "", func() string { return headOIDFor(f) })
		}
		if !trusted {
			return relSlash(root, f)
		}
	}
	for _, f := range snap.files {
		if !buildTrust.fileTrusted(f, snap.headOIDs[f], nil) {
			return relSlash(root, f)
		}
	}
	return ""
}

func relSlash(root, abs string) string {
	if rel, err := filepath.Rel(root, abs); err == nil {
		return filepath.ToSlash(rel)
	}
	return filepath.ToSlash(abs)
}

// chainBuildFiles lists the build files matching patterns that exist in dir
// and in each directory above it up to and including root. A dir outside root
// is checked on its own. Patterns ending in "/**" name directories and are
// left to the workspace listing.
func chainBuildFiles(root, dir string, patterns []string) []string {
	var out []string
	for {
		out = append(out, dirBuildFiles(dir, patterns)...)
		rel, err := filepath.Rel(root, dir)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return out
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return out
		}
		dir = parent
	}
}

// dirBuildFiles lists the entries of dir (or of a subdirectory a pattern
// names, such as .sourcekit-lsp/) that match patterns, case-insensitively —
// macOS and Windows resolve a differently-cased name to the same file.
func dirBuildFiles(dir string, patterns []string) []string {
	var out []string
	listed := map[string][]os.DirEntry{}
	list := func(d string) []os.DirEntry {
		if e, ok := listed[d]; ok {
			return e
		}
		e, _ := os.ReadDir(d)
		listed[d] = e
		return e
	}
	for _, pat := range patterns {
		if strings.HasSuffix(pat, "/**") {
			continue
		}
		parts := strings.Split(strings.ToLower(pat), "/")
		dirs := []string{dir}
		for i, part := range parts {
			var next []string
			for _, d := range dirs {
				for _, e := range list(d) {
					if ok, _ := path.Match(part, strings.ToLower(e.Name())); !ok {
						continue
					}
					full := filepath.Join(d, e.Name())
					if i == len(parts)-1 {
						if !e.IsDir() {
							out = append(out, full)
						}
					} else if isDirFollow(full) {
						next = append(next, full)
					}
				}
			}
			dirs = next
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func isDirFollow(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

// buildPathspecs turns patterns into git pathspecs matching at any depth.
func buildPathspecs(patterns []string) []string {
	out := make([]string, 0, len(patterns))
	for _, pat := range patterns {
		out = append(out, ":(glob,icase)**/"+pat)
	}
	return out
}

// headOIDFor returns the blob id HEAD records for f, asked of the repository
// that contains f's directory, or "" when HEAD has no such file (or there is
// no repository or HEAD). Used for chain files the workspace listing does not
// carry: new, ignored, or in a nested repository.
func headOIDFor(f string) string {
	ctx, cancel := context.WithTimeout(context.Background(), buildTrustGitTimeout)
	defer cancel()
	out, err := gitcmd.Run(ctx, filepath.Dir(f), "ls-tree", "-z", "HEAD", "--", "./"+filepath.Base(f))
	if err != nil {
		return ""
	}
	oids := parseLsTree(filepath.Dir(f), out)
	return oids[f]
}

// parseLsTree reads `git ls-tree -z` output (run with cwd base) into absolute
// path → blob id. Non-blob entries (trees, submodules) are skipped.
func parseLsTree(base string, out []byte) map[string]string {
	oids := map[string]string{}
	for _, rec := range bytes.Split(out, []byte{0}) {
		meta, name, ok := bytes.Cut(rec, []byte{'\t'})
		if !ok {
			continue
		}
		fields := strings.Fields(string(meta))
		if len(fields) != 3 || fields[1] != "blob" {
			continue
		}
		oids[filepath.Join(base, filepath.FromSlash(string(name)))] = fields[2]
	}
	return oids
}

// buildTrustSnapshot is the workspace-wide listing of build files for one
// root and pattern set: every tracked or untracked (not ignored) match, and
// the blob id HEAD records for each.
type buildTrustSnapshot struct {
	at       time.Time
	files    []string
	headOIDs map[string]string
}

type buildFileVerdict struct {
	info    os.FileInfo
	trusted bool
	oid     string
	at      time.Time
}

type buildTrustCache struct {
	mu        sync.Mutex
	snapshots map[string]*buildTrustSnapshot
	verdicts  map[string]buildFileVerdict
	now       func() time.Time
}

var buildTrust = &buildTrustCache{now: time.Now}

// snapshot returns the workspace listing for root, refreshing it when older
// than maxAge. Outside a git work tree it is empty: then only
// the directory chain is checked, and any build file found there counts as
// not committed.
func (c *buildTrustCache) snapshot(root string, patterns []string, maxAge time.Duration) *buildTrustSnapshot {
	key := root + "\x00" + strings.Join(patterns, "\x00")
	c.mu.Lock()
	snap := c.snapshots[key]
	now := c.now()
	c.mu.Unlock()
	if snap != nil && now.Sub(snap.at) < maxAge {
		return snap
	}
	snap = listBuildFiles(root, patterns)
	snap.at = now
	c.mu.Lock()
	if c.snapshots == nil {
		c.snapshots = map[string]*buildTrustSnapshot{}
	}
	c.snapshots[key] = snap
	c.mu.Unlock()
	return snap
}

func listBuildFiles(root string, patterns []string) *buildTrustSnapshot {
	snap := &buildTrustSnapshot{headOIDs: map[string]string{}}
	ctx, cancel := context.WithTimeout(context.Background(), buildTrustGitTimeout)
	defer cancel()
	args := append([]string{"ls-files", "-z", "--cached", "--others", "--exclude-standard", "--"}, buildPathspecs(patterns)...)
	out, err := gitcmd.Run(ctx, root, args...)
	if err != nil {
		return snap
	}
	var rels []string
	for _, rec := range bytes.Split(out, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		rel := string(rec)
		rels = append(rels, rel)
		snap.files = append(snap.files, filepath.Join(root, filepath.FromSlash(rel)))
	}
	slices.Sort(snap.files)
	snap.files = slices.Compact(snap.files)
	if len(rels) == 0 {
		return snap
	}
	lsTree := append([]string{"ls-tree", "-z", "HEAD", "--"}, rels...)
	if out, err := gitcmd.Run(ctx, root, lsTree...); err == nil {
		snap.headOIDs = parseLsTree(root, out)
	}
	// A listed file HEAD does not record is known to be uncommitted; mark it
	// so the chain check does not ask git about it again.
	for _, f := range snap.files {
		if _, ok := snap.headOIDs[f]; !ok {
			snap.headOIDs[f] = ""
		}
	}
	return snap
}

// fileTrusted reports whether f holds the blob oid (HEAD's copy). When
// resolve is non-nil the id is not known up front: resolve supplies it, and
// is called only when no cached verdict applies. A missing file is trusted
// (there is nothing to evaluate); a non-regular one, or one with no committed
// copy, is not. Verdicts are cached by identity, size and modification time
// (and by the blob id when it is known up front, so a moved HEAD is noticed);
// a negative one is re-checked after buildTrustNegativeTTL.
func (c *buildTrustCache) fileTrusted(f, oid string, resolve func() string) bool {
	info, err := os.Stat(f)
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	now := c.now()
	c.mu.Lock()
	v, ok := c.verdicts[f]
	c.mu.Unlock()
	if ok && (resolve != nil || v.oid == oid) && os.SameFile(v.info, info) && v.info.Size() == info.Size() &&
		v.info.ModTime().Equal(info.ModTime()) && (v.trusted || now.Sub(v.at) < buildTrustNegativeTTL) {
		return v.trusted
	}
	if resolve != nil {
		oid = resolve()
	}
	trusted := info.Mode().IsRegular() && oid != "" && contentMatchesBlob(f, info, oid)
	c.mu.Lock()
	if c.verdicts == nil {
		c.verdicts = map[string]buildFileVerdict{}
	}
	c.verdicts[f] = buildFileVerdict{info: info, trusted: trusted, oid: oid, at: now}
	c.mu.Unlock()
	return trusted
}

// contentMatchesBlob reports whether f's bytes hash to git blob oid (SHA-1 or
// SHA-256 object format, by the id's length). A checkout that converted line
// endings is compared with CRLF folded to LF, as git stores it.
func contentMatchesBlob(f string, info os.FileInfo, oid string) bool {
	if info.Size() > buildFileReadLimit {
		return false
	}
	fh, err := os.Open(f)
	if err != nil {
		return false
	}
	defer fh.Close()
	data, err := io.ReadAll(io.LimitReader(fh, buildFileReadLimit+1))
	if err != nil || len(data) > buildFileReadLimit {
		return false
	}
	if blobID(data, len(oid)) == oid {
		return true
	}
	if bytes.Contains(data, []byte("\r\n")) {
		return blobID(bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n")), len(oid)) == oid
	}
	return false
}

// blobID is git's object id for a blob with content data, in the object
// format whose hex ids are hexLen long; "" for an unknown format.
func blobID(data []byte, hexLen int) string {
	header := "blob " + strconv.Itoa(len(data)) + "\x00"
	switch hexLen {
	case 40:
		h := sha1.New() //nolint:gosec // git object id
		h.Write([]byte(header))
		h.Write(data)
		return hex.EncodeToString(h.Sum(nil))
	case 64:
		h := sha256.New()
		h.Write([]byte(header))
		h.Write(data)
		return hex.EncodeToString(h.Sum(nil))
	}
	return ""
}

// resetBuildTrustCache drops every cached listing and verdict. Test-only.
func resetBuildTrustCache() {
	buildTrust.mu.Lock()
	buildTrust.snapshots = nil
	buildTrust.verdicts = nil
	buildTrust.mu.Unlock()
}
