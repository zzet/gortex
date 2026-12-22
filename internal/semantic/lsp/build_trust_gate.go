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
	"gopkg.in/yaml.v3"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/gitcmd"
)

// ErrUntrustedBuild is returned when a language server that runs the indexed
// project's build code would start in, or open a document under, a workspace
// where the user has not turned it on, or whose build files are not the
// committed ones.
var ErrUntrustedBuild = errors.New("lsp: language server not used for this workspace")

// A server that runs the project's build code is off until the user turns it
// on (trustsBuild). Once on, this file's check is a second layer: a build file
// is trusted when its bytes are the ones committed at HEAD. One that is
// untracked, staged-only or modified is not — anything with write access to
// the tree, an agent session included, could have put it there — so a server
// that would evaluate it is neither started nor given documents.
//
// The check covers two sets of files. The build files in every directory
// from the document up to the workspace root are checked on each call, so a
// file written a moment ago, or an ignored one, is caught. The build files
// elsewhere in the workspace (a nested package another one depends on by
// path) come from a git listing of tracked and untracked, not ignored, files
// refreshed every buildTrustSnapshotTTL. Every verdict is cached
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
	// A provider configured without a registry spec: gate it as the registry
	// server for its language, but only for a language every registry server
	// of which runs project build code (a Python provider may be pyright).
	for _, lang := range p.languages {
		var gated *ServerSpec
		all := true
		for i := range Servers {
			if !slices.Contains(Servers[i].Languages, lang) {
				continue
			}
			if !gatesBuild(&Servers[i]) {
				all = false
				break
			}
			if gated == nil {
				gated = &Servers[i]
			}
		}
		if all && gated != nil {
			return gated
		}
	}
	return nil
}

// gatesBuild reports whether spec carries build trust rules.
func gatesBuild(spec *ServerSpec) bool {
	return spec != nil && spec.TrustBuildEnv != "" && (len(spec.BuildFiles) > 0 || spec.RunsProjectSource)
}

// buildTrustRefusal decides whether the server may start in root (absPath
// empty) or open absPath under root. A server that runs the project's build
// is off until the user trusts it (trustsBuild); once trusted, it is still
// kept away from build files that are not committed. It returns the reason
// and true when the server must not be used.
func (p *Provider) buildTrustRefusal(root, absPath string) (string, bool) {
	spec := p.buildGateSpec()
	if spec == nil {
		return "", false
	}
	if !trustsBuild(spec, root) {
		reason := buildTrustOffReason(spec, root)
		p.warnBuildTrustRefusal(spec.Name, root, reason)
		return reason, true
	}
	if spec.RunsProjectSource || len(spec.BuildFiles) == 0 || strings.TrimSpace(root) == "" {
		return "", false
	}
	rel := untrustedBuildFile(root, absPath, spec.BuildFiles)
	if rel == "" {
		return "", false
	}
	reason := fmt.Sprintf("%s skipped: build file %s is not committed or differs from HEAD, and %s would run it; it is used here again once the file is committed",
		spec.Name, rel, spec.Name)
	p.warnBuildTrustRefusal(spec.Name, root, reason)
	return reason, true
}

// buildTrustOffReason is the skip reason for a build-running server the user
// has not turned on in root.
func buildTrustOffReason(spec *ServerSpec, root string) string {
	what := "it runs the project's build code"
	if spec.RunsProjectSource {
		what = "loading a project runs its source code"
	}
	reason := fmt.Sprintf("%s is off: %s, so an agent that can edit the repository could make it run code as you. "+
		"Turn it on for projects you trust with `gortex config lsp-build-trust project <path>` (or `global`), "+
		"or set %s=1 in the daemon environment",
		spec.Name, what, spec.TrustBuildEnv)
	if root != "" {
		root = resolvedDir(root)
	}
	if _, inside := loadUserBuildTrust(root); inside != "" {
		reason += fmt.Sprintf("; the user config %s is not used for build trust because it lies inside %s",
			userConfigPath(), inside)
	}
	return reason
}

// userConfigPath is the user config that holds the build trust settings;
// swappable in tests.
var userConfigPath = config.DefaultGlobalConfigPath

// userTrust caches the lsp.build_trust block of the user config, and the
// repository roots it tracks, parsed again whenever the file's bytes change.
// The file is small and read only when a server is about to start, so it is
// compared by content: a rewrite of the same size inside one file-timestamp
// tick must not keep serving the previous settings. A repository's own
// .gortex.yaml has no such block.
var userTrust struct {
	mu      sync.Mutex
	path    string
	data    []byte
	loaded  bool
	trust   config.LSPBuildTrust
	tracked []string
}

// loadUserBuildTrust returns the user's build trust settings for a workspace
// rooted at root. A missing or unreadable file trusts nothing. So does a file
// inside a repository — root, a repository the file tracks, or the working
// directory — since that is repository content rather than the user's own
// config; inside then names the directory that contains it.
func loadUserBuildTrust(root string) (trust config.LSPBuildTrust, inside string) {
	path := userConfigPath()
	trust, tracked, ok := parseUserBuildTrust(path)
	if !ok {
		return config.LSPBuildTrust{}, ""
	}
	if inside := config.UserConfigInsideRoot(path, append(tracked, root)...); inside != "" {
		return config.LSPBuildTrust{}, inside
	}
	return trust, ""
}

// parseUserBuildTrust reads the user config at path, through the userTrust
// cache. ok is false when the file is missing, unreadable or malformed.
func parseUserBuildTrust(path string) (trust config.LSPBuildTrust, tracked []string, ok bool) {
	data, err := os.ReadFile(path)
	userTrust.mu.Lock()
	defer userTrust.mu.Unlock()
	if err != nil {
		userTrust.loaded = false
		return config.LSPBuildTrust{}, nil, false
	}
	if userTrust.loaded && userTrust.path == path && bytes.Equal(userTrust.data, data) {
		return userTrust.trust, slices.Clone(userTrust.tracked), true
	}
	var doc struct {
		LSP      config.GlobalLSPConfig          `yaml:"lsp"`
		Repos    []config.RepoEntry              `yaml:"repos"`
		Projects map[string]config.ProjectConfig `yaml:"projects"`
	}
	if yaml.Unmarshal(data, &doc) != nil {
		userTrust.loaded = false
		return config.LSPBuildTrust{}, nil, false
	}
	tracked = nil
	for _, r := range doc.Repos {
		tracked = append(tracked, r.Path)
	}
	for _, p := range doc.Projects {
		for _, r := range p.Repos {
			tracked = append(tracked, r.Path)
		}
	}
	userTrust.path, userTrust.data, userTrust.loaded = path, data, true
	userTrust.trust, userTrust.tracked = doc.LSP.BuildTrust, tracked
	return userTrust.trust, slices.Clone(tracked), true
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
	p.logger.Warn("lsp: language server not used for this workspace",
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

// linkOIDPrefix marks a HEAD entry that is a symbolic link (mode 120000): its
// blob holds the link's target text, not file content.
const linkOIDPrefix = "link:"

// parseLsTree reads `git ls-tree -z` output (run with cwd base) into absolute
// path → blob id, with linkOIDPrefix on symbolic links. Non-blob entries
// (trees, submodules) are skipped.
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
		oid := fields[2]
		if fields[0] == "120000" {
			oid = linkOIDPrefix + oid
		}
		oids[filepath.Join(base, filepath.FromSlash(string(name)))] = oid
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
	// target and targetInfo identify what a symbolic link resolved to, so a
	// change to the target is noticed as well as one to the link.
	target     string
	targetInfo os.FileInfo
}

type buildTrustCache struct {
	mu        sync.Mutex
	snapshots map[string]*buildTrustSnapshot
	verdicts  map[string]buildFileVerdict
	// listing holds the refresh in flight per key, so concurrent opens of
	// one workspace share a single git listing.
	listing map[string]*snapshotFlight
	now     func() time.Time
}

type snapshotFlight struct {
	done chan struct{}
	snap *buildTrustSnapshot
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
	if snap != nil && now.Sub(snap.at) < maxAge {
		c.mu.Unlock()
		return snap
	}
	if f := c.listing[key]; f != nil {
		// A refresh is already running; its result is at least as new as
		// this caller needs.
		c.mu.Unlock()
		<-f.done
		return f.snap
	}
	f := &snapshotFlight{done: make(chan struct{})}
	if c.listing == nil {
		c.listing = map[string]*snapshotFlight{}
	}
	c.listing[key] = f
	c.mu.Unlock()

	snap = listBuildFiles(root, patterns)
	snap.at = now
	c.mu.Lock()
	if c.snapshots == nil {
		c.snapshots = map[string]*buildTrustSnapshot{}
	}
	c.snapshots[key] = snap
	delete(c.listing, key)
	c.mu.Unlock()
	f.snap = snap
	close(f.done)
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
// copy, is not. A symbolic link is trusted when HEAD records the same link
// and its target is itself a committed, unchanged file. Verdicts are cached by
// identity, size and modification time (of the link and its target), and by
// the blob id when it is known up front, so a moved HEAD is noticed; a
// negative one is re-checked after buildTrustNegativeTTL.
func (c *buildTrustCache) fileTrusted(f, oid string, resolve func() string) bool {
	info, err := os.Lstat(f)
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	target, targetInfo := "", os.FileInfo(nil)
	if info.Mode()&os.ModeSymlink != 0 {
		if real, err := filepath.EvalSymlinks(f); err == nil {
			if ti, err := os.Stat(real); err == nil {
				target, targetInfo = real, ti
			}
		}
	}
	now := c.now()
	c.mu.Lock()
	v, ok := c.verdicts[f]
	c.mu.Unlock()
	if ok && (resolve != nil || v.oid == oid) && sameFileState(v.info, info) && v.target == target &&
		(v.targetInfo == nil) == (targetInfo == nil) && (targetInfo == nil || sameFileState(v.targetInfo, targetInfo)) &&
		(v.trusted || now.Sub(v.at) < buildTrustNegativeTTL) {
		return v.trusted
	}
	if resolve != nil {
		oid = resolve()
	}
	trusted := matchesHead(f, info, oid, target, targetInfo)
	c.mu.Lock()
	if c.verdicts == nil {
		c.verdicts = map[string]buildFileVerdict{}
	}
	c.verdicts[f] = buildFileVerdict{info: info, trusted: trusted, oid: oid, at: now, target: target, targetInfo: targetInfo}
	c.mu.Unlock()
	return trusted
}

func sameFileState(a, b os.FileInfo) bool {
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime()) && a.Mode() == b.Mode()
}

// matchesHead compares f (lstat info) with HEAD's entry oid.
func matchesHead(f string, info os.FileInfo, oid, target string, targetInfo os.FileInfo) bool {
	want, isLink := strings.CutPrefix(oid, linkOIDPrefix)
	if !isLink {
		return info.Mode().IsRegular() && oid != "" && contentMatchesBlob(f, info, oid)
	}
	if info.Mode()&os.ModeSymlink == 0 || targetInfo == nil || !targetInfo.Mode().IsRegular() {
		return false
	}
	text, err := os.Readlink(f)
	if err != nil || blobID([]byte(filepath.ToSlash(text)), len(want)) != want {
		return false
	}
	// The link is the committed one; what it points at must be committed too.
	targetOID := headOIDFor(target)
	return !strings.HasPrefix(targetOID, linkOIDPrefix) && targetOID != "" && contentMatchesBlob(target, targetInfo, targetOID)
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

// BuildRunningServers returns the registry servers that run the indexed
// project's build code and are therefore off until the user trusts them.
func BuildRunningServers() []*ServerSpec {
	var out []*ServerSpec
	for i := range Servers {
		if gatesBuild(&Servers[i]) {
			out = append(out, &Servers[i])
		}
	}
	return out
}

// SpecInstalled reports whether spec's server (or one of its alternative
// commands) is on PATH.
func SpecInstalled(spec *ServerSpec) bool { return specCommandAvailable(spec) }

// TrustBuildEnvsSet lists the build trust variables set to a truthy value in
// this process's environment, as "NAME=value", sorted.
func TrustBuildEnvsSet() []string {
	names := map[string]bool{TrustAllBuildsEnv: true}
	for i := range Servers {
		if Servers[i].TrustBuildEnv != "" {
			names[Servers[i].TrustBuildEnv] = true
		}
	}
	var out []string
	for name := range names {
		if envTruthy(name) {
			out = append(out, name+"="+os.Getenv(name))
		}
	}
	slices.Sort(out)
	return out
}
