package modules

import (
	"crypto/sha256"
	"encoding/hex"
	"path"
	"sort"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// CargoLockPackage is one resolved [[package]] entry of a Cargo.lock.
// Source is "" for workspace members and path dependencies, a
// `registry+<index-url>` for registry crates, and `git+<url>#<sha>`
// (with optional `?<params>`) for git dependencies.
type CargoLockPackage struct {
	Name         string
	Version      string
	Source       string
	Checksum     string
	Dependencies []CargoLockDependency
	// Line is the 1-based line of the entry's [[package]] header.
	Line int
	// EndLine is the last line of the entry's stanza (its final
	// declaration before the next [[package]] header), so a change
	// anywhere in the stanza — including the version line — maps
	// to this package.
	EndLine int
}

// CargoLockDependency is one entry of a lock package's `dependencies`
// list, in Cargo's own spelling: `name`, `name version`, or
// `name version (source)`. Version and Source are "" when Cargo
// omitted them because the name alone was unambiguous in the lock.
type CargoLockDependency struct {
	Name    string
	Version string
	Source  string
}

// ParseCargoLock reads a Cargo.lock and returns its resolved packages
// in file order. A malformed lockfile yields nil: callers fail closed
// rather than guessing at resolution.
func ParseCargoLock(source []byte) []CargoLockPackage {
	if len(source) == 0 {
		return nil
	}
	var lock struct {
		Package []struct {
			Name         string   `toml:"name"`
			Version      string   `toml:"version"`
			Source       string   `toml:"source"`
			Checksum     string   `toml:"checksum"`
			Dependencies []string `toml:"dependencies"`
		} `toml:"package"`
	}
	if err := toml.Unmarshal(source, &lock); err != nil {
		return nil
	}
	lines := cargoLockPackageLines(source)
	allLines := strings.Split(string(source), "\n")
	// Header lines pair with decoded packages by position. Extra
	// spacing or a trailing comment is tolerated by the scan, but
	// any count mismatch drops line info entirely rather than
	// shifting every later span.
	if len(lines) != len(lock.Package) {
		lines = nil
	}
	out := make([]CargoLockPackage, 0, len(lock.Package))
	for i, p := range lock.Package {
		pkg := CargoLockPackage{
			Name: p.Name, Version: p.Version, Source: p.Source, Checksum: p.Checksum,
		}
		if i < len(lines) {
			pkg.Line = lines[i]
			end := len(allLines)
			if i+1 < len(lines) {
				end = lines[i+1] - 1
			}
			for end > pkg.Line && strings.TrimSpace(allLines[end-1]) == "" {
				end--
			}
			pkg.EndLine = end
		}
		for _, dep := range p.Dependencies {
			pkg.Dependencies = append(pkg.Dependencies, ParseCargoLockDependency(dep))
		}
		out = append(out, pkg)
	}
	return out
}

// cargoLockPackageLines returns the 1-based line of each [[package]]
// header, in file order. A trailing comment is tolerated.
func cargoLockPackageLines(source []byte) []int {
	var lines []int
	for i, line := range strings.Split(string(source), "\n") {
		trimmed := strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(trimmed, "[[package]]"); ok {
			if rest = strings.TrimSpace(rest); rest == "" || strings.HasPrefix(rest, "#") {
				lines = append(lines, i+1)
			}
		}
	}
	return lines
}

// ParseCargoLockDependency parses one Cargo.lock dependency string:
// `name`, `name version`, or `name version (source)`.
func ParseCargoLockDependency(s string) CargoLockDependency {
	s = strings.TrimSpace(s)
	dep := CargoLockDependency{}
	if i := strings.Index(s, "("); i >= 0 {
		if j := strings.LastIndex(s, ")"); j > i {
			dep.Source = strings.TrimSpace(s[i+1 : j])
		}
		s = strings.TrimSpace(s[:i])
	}
	fields := strings.Fields(s)
	if len(fields) > 0 {
		dep.Name = fields[0]
	}
	if len(fields) > 1 {
		dep.Version = fields[1]
	}
	return dep
}

// CargoLockIndex is a reusable lookup over one lock's packages by
// name, narrowed by the version/source a dependency entry spells.
// Building it once keeps lock-wide scans linear in the dependency
// records instead of quadratic in the package count.
type CargoLockIndex struct {
	lock   []CargoLockPackage
	byName map[string][]int
}

// NewCargoLockIndex indexes lock by package name.
func NewCargoLockIndex(lock []CargoLockPackage) *CargoLockIndex {
	ix := &CargoLockIndex{lock: lock, byName: make(map[string][]int, len(lock))}
	for i, p := range lock {
		ix.byName[p.Name] = append(ix.byName[p.Name], i)
	}
	return ix
}

// Lookup returns the indices of packages named name whose version
// and source match the spelled fields ("" matches any).
func (ix *CargoLockIndex) Lookup(name, version, source string) []int {
	var out []int
	for _, i := range ix.byName[name] {
		p := ix.lock[i]
		if version != "" && p.Version != version {
			continue
		}
		if source != "" && p.Source != source {
			continue
		}
		out = append(out, i)
	}
	return out
}

// OwnPackageIndex finds the source-less lock entry for a package
// name+version (the manifest's own entry), or -1 when absent or
// claimed by two entries.
func (ix *CargoLockIndex) OwnPackageIndex(name, version string) int {
	found := -1
	for _, i := range ix.byName[name] {
		p := ix.lock[i]
		if p.Source != "" {
			continue
		}
		if version != "" && p.Version != version {
			continue
		}
		if found >= 0 {
			return -1
		}
		found = i
	}
	return found
}

// CargoSourceFingerprint is a short digest of a lock package source.
// Lock entry IDs and metadata carry this instead of the raw source
// URL, which can embed credentials.
func CargoSourceFingerprint(source string) string {
	sum := sha256.Sum256([]byte(source))
	return hex.EncodeToString(sum[:4])
}

// CargoLockEntryIDs returns the file-owned graph ID of every lock
// package, parallel to lock: `<lockPath>::package:<name>@<version>`.
// Entries sharing a name and version from different sources (a git
// fork beside the registry crate in one lock) get a source
// fingerprint suffix so they never collide — and the same name and
// version in two different lockfiles never shares an ID either.
func CargoLockEntryIDs(lockPath string, lock []CargoLockPackage) []string {
	counts := make(map[string]int, len(lock))
	for _, p := range lock {
		counts[p.Name+"@"+p.Version]++
	}
	ids := make([]string, len(lock))
	for i, p := range lock {
		id := lockPath + "::package:" + p.Name + "@" + p.Version
		if counts[p.Name+"@"+p.Version] > 1 {
			id += "#" + CargoSourceFingerprint(p.Source)
		}
		ids[i] = id
	}
	return ids
}

// CargoDepDecl is one dependency as declared in a manifest. Key is
// the manifest key as written (the import name for a renamed
// dependency); Package is the real crate name (`package = "..."` or
// Key). Kind is "", "dev", or "build".
type CargoDepDecl struct {
	Key         string
	Package     string
	Requirement string
	Git         string
	Path        string
	Registry    string
	Workspace   bool
	Kind        string
}

type cargoManifestShape struct {
	Package struct {
		Name    string `toml:"name"`
		Version any    `toml:"version"`
	} `toml:"package"`
	Workspace struct {
		Members        []string       `toml:"members"`
		DefaultMembers []string       `toml:"default-members"`
		Exclude        []string       `toml:"exclude"`
		Dependencies   map[string]any `toml:"dependencies"`
		Package        struct {
			Version string `toml:"version"`
		} `toml:"package"`
	} `toml:"workspace"`
	Dependencies      map[string]any `toml:"dependencies"`
	DevDependencies   map[string]any `toml:"dev-dependencies"`
	DevDependenciesU  map[string]any `toml:"dev_dependencies"`
	BuildDependencies map[string]any `toml:"build-dependencies"`
	Target            map[string]struct {
		Dependencies      map[string]any `toml:"dependencies"`
		DevDependencies   map[string]any `toml:"dev-dependencies"`
		BuildDependencies map[string]any `toml:"build-dependencies"`
	} `toml:"target"`
}

func parseCargoManifest(source []byte) (cargoManifestShape, bool) {
	var m cargoManifestShape
	if len(source) == 0 {
		return m, false
	}
	if err := toml.Unmarshal(source, &m); err != nil {
		return m, false
	}
	return m, true
}

func cargoDeclFromRaw(key, kind string, raw any) CargoDepDecl {
	d := CargoDepDecl{Key: key, Package: key, Kind: kind}
	switch v := raw.(type) {
	case string:
		d.Requirement = v
	case map[string]any:
		if s, ok := v["version"].(string); ok {
			d.Requirement = s
		}
		if s, ok := v["package"].(string); ok && s != "" {
			d.Package = s
		}
		if s, ok := v["git"].(string); ok {
			d.Git = s
		}
		if s, ok := v["path"].(string); ok {
			d.Path = s
		}
		if s, ok := v["registry"].(string); ok {
			d.Registry = s
		}
		if b, ok := v["workspace"].(bool); ok && b {
			d.Workspace = true
		}
	}
	return d
}

func cargoDeclsFromBlock(out []CargoDepDecl, block map[string]any, kind string) []CargoDepDecl {
	if len(block) == 0 {
		return out
	}
	keys := make([]string, 0, len(block))
	for k := range block {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, cargoDeclFromRaw(k, kind, block[k]))
	}
	return out
}

// ParseCargoManifestDeps lists every dependency a manifest declares:
// [dependencies], [dev-dependencies], [build-dependencies], and the
// target-specific forms of each. Dotted-key spellings
// (`serde.workspace = true`) unmarshal to the same nested map as the
// inline-table form, so one shape covers both.
func ParseCargoManifestDeps(source []byte) []CargoDepDecl {
	m, ok := parseCargoManifest(source)
	if !ok {
		return nil
	}
	return cargoManifestDeclsFrom(m)
}

func cargoManifestDeclsFrom(m cargoManifestShape) []CargoDepDecl {
	var decls []CargoDepDecl
	decls = cargoDeclsFromBlock(decls, m.Dependencies, "")
	decls = cargoDeclsFromBlock(decls, m.DevDependencies, "dev")
	decls = cargoDeclsFromBlock(decls, m.DevDependenciesU, "dev")
	decls = cargoDeclsFromBlock(decls, m.BuildDependencies, "build")
	targets := make([]string, 0, len(m.Target))
	for t := range m.Target {
		targets = append(targets, t)
	}
	sort.Strings(targets)
	for _, t := range targets {
		tb := m.Target[t]
		decls = cargoDeclsFromBlock(decls, tb.Dependencies, "")
		decls = cargoDeclsFromBlock(decls, tb.DevDependencies, "dev")
		decls = cargoDeclsFromBlock(decls, tb.BuildDependencies, "build")
	}
	return decls
}

// ParseCargoWorkspaceDeps indexes a workspace root's
// [workspace.dependencies] by declared key.
func ParseCargoWorkspaceDeps(source []byte) map[string]CargoDepDecl {
	m, ok := parseCargoManifest(source)
	if !ok {
		return nil
	}
	return cargoWorkspaceDeclsFrom(m)
}

// ExpandCargoInheritedDeps replaces each `workspace = true`
// declaration with the workspace declaration it inherits (the
// member's own key and kind win; version/package/source come from
// the root). Unresolvable inherited declarations are dropped.
func ExpandCargoInheritedDeps(decls []CargoDepDecl, ws map[string]CargoDepDecl) []CargoDepDecl {
	if len(ws) == 0 {
		out := decls[:0]
		for _, d := range decls {
			if !d.Workspace {
				out = append(out, d)
			}
		}
		return out
	}
	out := make([]CargoDepDecl, 0, len(decls))
	for _, d := range decls {
		if !d.Workspace {
			out = append(out, d)
			continue
		}
		base, found := ws[d.Key]
		if !found && d.Package != d.Key {
			base, found = ws[d.Package]
		}
		if !found {
			continue
		}
		base.Key = d.Key
		base.Kind = d.Kind
		if d.Package != d.Key {
			base.Package = d.Package
		}
		out = append(out, base)
	}
	return out
}

// CargoResolvedDep is one declaration the lock proves, with the
// index of its resolved package in the lock slice.
type CargoResolvedDep struct {
	Decl      CargoDepDecl
	LockIndex int
}

// ResolveCargoDeps resolves a manifest's declarations (after
// workspace inheritance) against its workspace lock. The only
// evidence accepted is the manifest package's own lock entry — the
// entry Cargo itself wrote for this package — narrowed by the
// declaration's source facts (git URL, path, registry). A
// declaration the evidence leaves ambiguous or absent resolves to
// nothing: no version requirement is ever evaluated to guess a
// version, a requirement the locked version plainly cannot satisfy
// vetoes the claim, and a stale lock entry is never papered over by
// name lookup. rootSrc may be nil when the manifest roots its own
// workspace.
func ResolveCargoDeps(manifestSrc, rootSrc []byte, lock []CargoLockPackage) []CargoResolvedDep {
	return ResolveCargoDepsIndexed(manifestSrc, rootSrc, NewCargoLockIndex(lock))
}

// ResolveCargoDepsIndexed is ResolveCargoDeps over a shared lock
// index, so a workspace refresh builds the index once per lock
// instead of once per manifest.
func ResolveCargoDepsIndexed(manifestSrc, rootSrc []byte, ix *CargoLockIndex) []CargoResolvedDep {
	p := ParseCargoManifest(manifestSrc)
	var root *CargoParsedManifest
	if rootSrc != nil {
		r := ParseCargoManifest(rootSrc)
		root = &r
	}
	return ResolveCargoDepsParsed(&p, root, ix)
}

// CargoParsedManifest is one manifest parsed once: its
// declarations, workspace facts, and package identity. A workspace
// refresh parses each manifest and the root exactly once and
// reuses these across candidates.
type CargoParsedManifest struct {
	Decls                   []CargoDepDecl
	WorkspaceDeps           map[string]CargoDepDecl
	Info                    CargoWorkspaceInfo
	PackageName             string
	PackageVersion          string
	VersionInherited        bool
	WorkspacePackageVersion string
}

// ParseCargoManifest parses one manifest into a CargoParsedManifest.
// A malformed manifest yields the zero value (no declarations, no
// package), which resolves nothing.
func ParseCargoManifest(source []byte) CargoParsedManifest {
	m, ok := parseCargoManifest(source)
	if !ok {
		return CargoParsedManifest{}
	}
	p := CargoParsedManifest{
		Decls:                   cargoManifestDeclsFrom(m),
		WorkspaceDeps:           cargoWorkspaceDeclsFrom(m),
		Info:                    cargoWorkspaceInfoFrom(m, source),
		PackageName:             m.Package.Name,
		WorkspacePackageVersion: m.Workspace.Package.Version,
	}
	if v, isStr := m.Package.Version.(string); isStr {
		p.PackageVersion = v
	} else if tbl, isMap := m.Package.Version.(map[string]any); isMap {
		if b, isBool := tbl["workspace"].(bool); isBool && b {
			p.VersionInherited = true
		}
	}
	return p
}

// ResolveCargoDepsParsed resolves a parsed manifest's declarations
// against a shared lock index. root may be nil (the manifest roots
// its own workspace).
func ResolveCargoDepsParsed(p, root *CargoParsedManifest, ix *CargoLockIndex) []CargoResolvedDep {
	if ix == nil || p == nil {
		return nil
	}
	wsDecls := p.WorkspaceDeps
	if root != nil {
		wsDecls = root.WorkspaceDeps
	}
	decls := ExpandCargoInheritedDeps(append([]CargoDepDecl(nil), p.Decls...), wsDecls)
	version := p.PackageVersion
	if p.VersionInherited {
		// Only an explicit `version.workspace = true` inherits;
		// an omitted version is Cargo's 0.0.0 default, matched by
		// name alone below.
		version = p.WorkspacePackageVersion
		if root != nil {
			version = root.WorkspacePackageVersion
		}
	}
	ownIdx := ix.OwnPackageIndex(p.PackageName, version)
	if ownIdx < 0 {
		return nil
	}
	own := &ix.lock[ownIdx]
	var out []CargoResolvedDep
	for _, d := range decls {
		if idx, ok := resolveCargoDecl(d, own, ix); ok {
			out = append(out, CargoResolvedDep{Decl: d, LockIndex: idx})
		}
	}
	return out
}

func cargoWorkspaceDeclsFrom(m cargoManifestShape) map[string]CargoDepDecl {
	if len(m.Workspace.Dependencies) == 0 {
		return nil
	}
	out := make(map[string]CargoDepDecl, len(m.Workspace.Dependencies))
	for _, d := range cargoDeclsFromBlock(nil, m.Workspace.Dependencies, "") {
		out[d.Key] = d
	}
	return out
}

// resolveCargoDecl resolves one declaration through the manifest
// package's own lock entry: the candidates are the lock packages
// the entry itself names for this crate, narrowed by the
// declaration's source facts. Exactly one candidate resolves;
// anything else fails closed.
func resolveCargoDecl(d CargoDepDecl, own *CargoLockPackage, ix *CargoLockIndex) (int, bool) {
	type candidate struct {
		index    int
		explicit bool
	}
	var candidates []candidate
	for _, dep := range own.Dependencies {
		if dep.Name != d.Package {
			continue
		}
		for _, i := range ix.Lookup(dep.Name, dep.Version, dep.Source) {
			if !cargoSourceMatches(d, ix.lock[i]) {
				continue
			}
			seen := false
			for j := range candidates {
				if candidates[j].index == i {
					candidates[j].explicit = candidates[j].explicit || dep.Version != ""
					seen = true
					break
				}
			}
			if !seen {
				candidates = append(candidates, candidate{index: i, explicit: dep.Version != ""})
			}
		}
	}
	if len(candidates) > 1 && d.Requirement != "" {
		// Renamed majors (rand 0.8 beside rand07): the lock itself
		// explicitly names every candidate's version, so dropping
		// candidates the requirement plainly excludes stays
		// evidence-only. Bare owner entries never reach here as
		// explicit, and the ambiguity guard below stays intact.
		allExplicit := true
		for _, c := range candidates {
			if !c.explicit {
				allExplicit = false
				break
			}
		}
		if allExplicit {
			var kept []candidate
			for _, c := range candidates {
				if !cargoReqProvablyIncompatible(ix.lock[c.index].Version, d.Requirement) {
					kept = append(kept, c)
				}
			}
			candidates = kept
		}
	}
	if len(candidates) != 1 {
		return 0, false
	}
	// The requirement never disambiguates bare candidates
	// (ambiguity above already failed closed); it only vetoes the
	// sole candidate when the locked version plainly cannot
	// satisfy it — a stale lock after an incompatible manifest edit.
	if d.Requirement != "" && cargoReqProvablyIncompatible(ix.lock[candidates[0].index].Version, d.Requirement) {
		return 0, false
	}
	return candidates[0].index, true
}

// cargoReqProvablyIncompatible reports whether locked version
// plainly cannot satisfy requirement: exact-version mismatch,
// caret/tilde/wildcard range exclusion, or a violated bound,
// judged on numeric cores only. Anything unparseable (pre-releases,
// odd spellings) is not provable and returns false, leaving the
// lock evidence to decide. This never proves compatibility — it
// only vetoes the sole candidate a stale lock would otherwise
// claim after a manifest requirement changed incompatibly; it
// never picks among multiple candidates.
func cargoReqProvablyIncompatible(version, requirement string) bool {
	locked, ok := cargoNumericCore(version)
	if !ok || strings.Contains(version, "-") {
		return false
	}
	for _, clause := range strings.Split(requirement, ",") {
		clause = strings.TrimSpace(clause)
		if clause == "" || clause == "*" {
			continue
		}
		if cargoClauseProvablyIncompatible(locked, clause) {
			return true
		}
	}
	return false
}

func cargoClauseProvablyIncompatible(locked []uint64, clause string) bool {
	op := "^"
	rest := clause
	for _, prefix := range []string{">=", "<=", ">", "<", "=", "~", "^"} {
		if strings.HasPrefix(rest, prefix) {
			op = prefix
			rest = strings.TrimSpace(rest[len(prefix):])
			break
		}
	}
	if strings.Contains(rest, "-") {
		return false
	}
	parts, wildcard, ok := cargoRequirementParts(rest)
	if !ok {
		return false
	}
	if len(parts) > 3 {
		// More than three numeric components is not valid Cargo
		// syntax (though it is valid TOML): fail closed instead of
		// indexing past the padded three-component locked version.
		return true
	}
	if wildcard {
		for i, want := range parts {
			if locked[i] != want {
				return true
			}
		}
		return false
	}
	if len(parts) == 0 {
		return false
	}
	cmp := func(a, b []uint64) int {
		for i := range 3 {
			var av, bv uint64
			if i < len(a) {
				av = a[i]
			}
			if i < len(b) {
				bv = b[i]
			}
			if av != bv {
				if av < bv {
					return -1
				}
				return 1
			}
		}
		return 0
	}
	lower := cargoPad3(parts)
	switch op {
	case "=":
		for i, want := range parts {
			if locked[i] != want {
				return true
			}
		}
		return false
	case ">=":
		return cmp(locked, lower) < 0
	case "<=":
		// Partial <= admits the whole last specified series:
		// <=1.2 means <1.3.0 (so 1.2.5 satisfies it).
		if len(parts) < 3 {
			return cmp(locked, cargoBump3(parts, len(parts)-1)) >= 0
		}
		return cmp(locked, lower) > 0
	case ">":
		// Partial > starts at the next series: >1.2 means >=1.3.0.
		if len(parts) < 3 {
			return cmp(locked, cargoBump3(parts, len(parts)-1)) < 0
		}
		return cmp(locked, lower) <= 0
	case "<":
		return cmp(locked, lower) >= 0
	case "~":
		// ~1.2.3 and ~1.2 both cap below 1.3.0; ~1 caps below 2.0.0.
		at := 0
		if len(parts) >= 2 {
			at = 1
		}
		return cmp(locked, lower) < 0 || cmp(locked, cargoBump3(parts, at)) >= 0
	default: // "^" and bare requirements are caret in Cargo.
		at := len(parts) - 1
		for i, p := range parts {
			if p != 0 {
				at = i
				break
			}
		}
		return cmp(locked, lower) < 0 || cmp(locked, cargoBump3(parts, at)) >= 0
	}
}

// cargoNumericCore parses a version's numeric core (major[.minor[.patch]]).
func cargoNumericCore(s string) ([]uint64, bool) {
	parts, _, ok := cargoRequirementParts(s)
	if !ok || len(parts) == 0 {
		return nil, false
	}
	return cargoPad3(parts), true
}

func cargoRequirementParts(s string) (parts []uint64, wildcard bool, ok bool) {
	s = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(s), "v"))
	if i := strings.IndexAny(s, "-+"); i >= 0 {
		s = s[:i]
	}
	if s == "" {
		return nil, false, false
	}
	for _, seg := range strings.Split(s, ".") {
		if seg == "*" || seg == "x" || seg == "X" {
			return parts, true, true
		}
		var n uint64
		for _, c := range seg {
			if c < '0' || c > '9' {
				return nil, false, false
			}
			n = n*10 + uint64(c-'0')
		}
		if seg == "" {
			return nil, false, false
		}
		parts = append(parts, n)
	}
	return parts, false, true
}

func cargoPad3(parts []uint64) []uint64 {
	out := make([]uint64, 3)
	copy(out, parts)
	return out
}

func cargoBump3(parts []uint64, at int) []uint64 {
	out := cargoPad3(parts)
	out[at]++
	for i := at + 1; i < 3; i++ { // non-zero start: clear lower parts
		out[i] = 0
	}
	return out
}

func cargoSourceMatches(d CargoDepDecl, p CargoLockPackage) bool {
	switch {
	case d.Path != "":
		return p.Source == ""
	case d.Git != "":
		src, ok := strings.CutPrefix(p.Source, "git+")
		if !ok {
			return false
		}
		if i := strings.IndexAny(src, "?#"); i >= 0 {
			src = src[:i]
		}
		return src == d.Git
	case d.Registry != "":
		return strings.HasPrefix(p.Source, "registry+") || strings.HasPrefix(p.Source, "sparse+")
	}
	return true
}

// CargoWorkspaceInfo is the [workspace] shape of one manifest.
type CargoWorkspaceInfo struct {
	HasWorkspace bool
	Members      []string
	Exclude      []string
	// HasMembers records whether the members key is present at all;
	// Cargo defaults an absent key to the root package alone.
	HasMembers bool
}

// ParseCargoWorkspaceInfo inspects a manifest's [workspace] table.
func ParseCargoWorkspaceInfo(source []byte) CargoWorkspaceInfo {
	m, ok := parseCargoManifest(source)
	if !ok {
		return CargoWorkspaceInfo{}
	}
	return cargoWorkspaceInfoFrom(m, source)
}

func cargoWorkspaceInfoFrom(m cargoManifestShape, source []byte) CargoWorkspaceInfo {
	info := CargoWorkspaceInfo{
		Members:    m.Workspace.Members,
		Exclude:    m.Workspace.Exclude,
		HasMembers: m.Workspace.Members != nil,
	}
	if info.HasMembers || len(m.Workspace.DefaultMembers) > 0 || len(info.Exclude) > 0 ||
		len(m.Workspace.Dependencies) > 0 || m.Workspace.Package.Version != "" {
		info.HasWorkspace = true
		return info
	}
	for _, line := range strings.Split(string(source), "\n") {
		if strings.TrimSpace(line) == "[workspace]" {
			info.HasWorkspace = true
			break
		}
	}
	return info
}

// CargoWorkspaceClaims reports whether the workspace rooted at this
// manifest claims the package directory relDir (slash-separated,
// relative to the root; "." is the root itself). Member patterns are
// directory paths or single-level globs (`crates/*`).
func CargoWorkspaceClaims(info CargoWorkspaceInfo, relDir string) bool {
	relDir = strings.Trim(relDir, "/")
	if relDir == "" {
		relDir = "."
	}
	for _, ex := range info.Exclude {
		if cargoDirPatternMatches(ex, relDir) {
			return false
		}
	}
	if !info.HasMembers {
		return relDir == "."
	}
	for _, member := range info.Members {
		if cargoDirPatternMatches(member, relDir) {
			return true
		}
	}
	return false
}

func cargoDirPatternMatches(pattern, relDir string) bool {
	pattern = strings.Trim(strings.TrimSpace(pattern), "/")
	if pattern == "" {
		pattern = "."
	}
	if pattern == relDir {
		return true
	}
	if !strings.ContainsAny(pattern, "*?[") {
		return false
	}
	return cargoSegmentsMatch(strings.Split(pattern, "/"), strings.Split(relDir, "/"))
}

// cargoSegmentsMatch matches glob segments over a relative dir:
// `*` stays within one segment, `**` spans zero or more segments
// (`crates/**` claims arbitrarily nested members).
func cargoSegmentsMatch(pats, segs []string) bool {
	if len(pats) == 0 {
		return len(segs) == 0
	}
	if pats[0] == "**" {
		for i := range len(segs) + 1 {
			if cargoSegmentsMatch(pats[1:], segs[i:]) {
				return true
			}
		}
		return false
	}
	if len(segs) == 0 {
		return false
	}
	ok, err := path.Match(pats[0], segs[0])
	return err == nil && ok && cargoSegmentsMatch(pats[1:], segs[1:])
}
