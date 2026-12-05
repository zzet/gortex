package indexer

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zzet/gortex/internal/modules"
	"github.com/zzet/gortex/internal/resolver"
)

func (mi *MultiIndexer) npmPackageRoots() (roots, workspaces map[string]string) {
	roots = map[string]string{}
	workspaces = map[string]string{}
	for prefix, meta := range mi.AllMetadata() {
		if meta != nil && meta.RootPath != "" {
			roots[prefix] = meta.RootPath
			workspaces[prefix] = prefix
			if idx := mi.GetIndexer(prefix); idx != nil && idx.WorkspaceID() != "" {
				workspaces[prefix] = idx.WorkspaceID()
			}
		}
	}
	return roots, workspaces
}

// npmPackageLookup gives each resolver an immutable manifest snapshot. Unchanged
// roots, config and manifest/directory stamps share the previous lookup.
func (mi *MultiIndexer) npmPackageLookup() resolver.NpmPackageLookup {
	lookup, _ := mi.npmPackageLookups()
	return lookup
}

// npmPackageLookups returns the tracked npm package lookup for one resolver
// pass and the scope of that pass's require re-check. Both read the same
// lazily loaded snapshot, so a re-check is only recorded as complete for
// the package set its stale checks actually used.
func (mi *MultiIndexer) npmPackageLookups() (resolver.NpmPackageLookup, resolver.NpmRequireRecheck) {
	roots, workspaces := mi.npmPackageRoots()
	if len(roots) == 0 {
		return nil, nil
	}
	var once sync.Once
	var snap *npmPackageSnapshot
	load := func() *npmPackageSnapshot {
		once.Do(func() { snap = mi.loadNpmPackageSnapshotFor(roots, workspaces) })
		return snap
	}
	lookup := func(specifier string) map[string]resolver.NpmPackageTarget {
		if s := load(); s != nil && s.lookup != nil {
			return s.lookup(specifier)
		}
		return nil
	}
	recheck := func() ([]string, func()) {
		s := load()
		if s == nil {
			return nil, nil
		}
		done := func() { mi.npmRequireChecked.Store(s) }
		if mi.npmRequireChecked.Load() != s {
			return nil, done
		}
		repos := make([]string, 0, len(s.repoPackages))
		for repo := range s.repoPackages {
			repos = append(repos, repo)
		}
		return repos, done
	}
	return lookup, recheck
}

func (mi *MultiIndexer) loadNpmPackageSnapshot() *npmPackageSnapshot {
	roots, workspaces := mi.npmPackageRoots()
	if len(roots) == 0 {
		return nil
	}
	return mi.loadNpmPackageSnapshotFor(roots, workspaces)
}

func (mi *MultiIndexer) loadNpmPackageSnapshotFor(roots, workspaces map[string]string) *npmPackageSnapshot {
	type entry struct {
		dir          string
		workspaceID  string
		exports      *packageExports
		declared     map[string]string
		typesExports map[string]string
		arrayRoot    npmArrayRoot
		hasExports   bool
		types        string
		main         string

		recognizedRoot bool
	}
	mi.npmPackageMu.Lock()
	defer mi.npmPackageMu.Unlock()
	var revision uint64
	if mi.configMgr != nil {
		revision = mi.configMgr.Revision()
	}
	prior := mi.npmPackageCache
	if prior != nil && prior.revision == revision && maps.Equal(prior.roots, roots) && maps.Equal(prior.workspaces, workspaces) && prior.unchanged() {
		return prior
	}
	// Taken before the first stat, so a racy stamp is never judged against a later time.
	stampedAt := time.Now()
	files := make(map[string]npmPackageFileStamp)
	watch := func(file string) { files[file] = npmPackageStamp(file) }
	packages := map[string][]entry{}
	repoPackages := map[string]map[string]struct{}{}
	h := newFingerprintHasher()
	for _, prefix := range slices.Sorted(maps.Keys(roots)) {
		root := roots[prefix]
		watch(filepath.Join(root, "package.json"))
		watch(filepath.Join(root, "pnpm-workspace.yaml"))
		rootSrc, rootOK := readDiskFile(joinPath(root, "package.json"))
		workspace := &modules.WorkspaceManifest{Ecosystem: modules.WorkspaceNPM, Patterns: modules.ParsePackageJSONWorkspaces(rootSrc)}
		if len(workspace.Patterns) == 0 {
			src, _ := readDiskFile(joinPath(root, "pnpm-workspace.yaml"))
			workspace.Ecosystem = modules.WorkspacePnpm
			workspace.Patterns = modules.ParsePnpmWorkspaceYAML(src)
		}
		if len(workspace.Patterns) > 0 {
			watch(root)
			watchNpmWorkspacePaths(root, workspace.Patterns, watch)
		}
		dirs := []string{"."}
		for _, member := range modules.ResolveWorkspaceMembers(root, workspace) {
			dirs = append(dirs, member.Dir)
		}
		writeFingerprintString(h, prefix)
		writeFingerprintString(h, workspaces[prefix])
		for _, dir := range dirs {
			if path.IsAbs(dir) || hasDotDotSegment(dir) {
				continue
			}
			src, ok := rootSrc, rootOK
			if dir != "." {
				src, ok = readDiskFile(joinPath(root, joinRel(dir, "package.json")))
			}
			writeFingerprintBool(h, true)
			writeFingerprintString(h, dir)
			writeFingerprintBool(h, ok)
			writeFingerprintBytes(h, src)
			var manifest struct {
				Name    string          `json:"name"`
				Exports json.RawMessage `json:"exports"`
				Types   string          `json:"types"`
				Main    string          `json:"main"`
			}
			if json.Unmarshal(src, &manifest) != nil || manifest.Name == "" {
				continue
			}
			var conditions map[string]json.RawMessage
			_ = json.Unmarshal(manifest.Exports, &conditions)
			if root, ok := conditions["."]; ok {
				conditions = nil
				_ = json.Unmarshal(root, &conditions)
			}
			exports := parsePackageExports(src)
			declared := declaredNpmExports(manifest.Exports)
			// Keep unsupported and blocked keys in the target map so an
			// exact key cannot fall through to a broader wildcard target.
			if exports != nil {
				for key := range declared {
					if _, ok := exports.subpaths[key]; !ok {
						exports.subpaths[key] = ""
					}
				}
			}
			packages[manifest.Name] = append(packages[manifest.Name], entry{
				recognizedRoot: hasRecognizedNpmCondition(conditions),

				dir: path.Join(prefix, dir), workspaceID: workspaces[prefix], exports: exports, declared: declared, typesExports: npmTypesExportTargets(manifest.Exports), arrayRoot: npmExportsArrayRoot(manifest.Exports), hasExports: hasPackageExports(manifest.Exports), types: manifest.Types, main: manifest.Main,
			})
			if repoPackages[prefix] == nil {
				repoPackages[prefix] = make(map[string]struct{})
			}
			repoPackages[prefix][manifest.Name] = struct{}{}
		}
		writeFingerprintBool(h, false)
	}
	lookup := func(specifier string) map[string]resolver.NpmPackageTarget {
		name, sub := splitPackageSpecifier(specifier)
		if name == "" || hasDotDotSegment(sub) || len(packages[name]) == 0 {
			return nil
		}
		targets := map[string]resolver.NpmPackageTarget{}
		for _, pkg := range packages[name] {
			targets[pkg.dir] = resolver.NpmPackageTarget{WorkspaceID: pkg.workspaceID}
			var target string
			if pkg.exports != nil {
				target = resolveExportsSubpath(pkg.exports.subpaths, sub)
			}
			declaration := resolveExportsSubpath(pkg.declared, sub)
			if pkg.hasExports && declaration != "declared" {
				continue
			}
			if sub == "" && pkg.arrayRoot.isArray {
				// Node picks the first supported array target before it looks at
				// the filesystem; an array of only null items blocks the root.
				if pkg.arrayRoot.blocked {
					continue
				}
				target = pkg.arrayRoot.target
			}
			if sub == "" && target == "" && pkg.recognizedRoot {
				continue // A recognized null/empty root blocks legacy candidates.
			}
			// Root entries with unsupported conditions keep legacy candidates.
			// A subpath must name its target; never invent a directory probe.
			paths := []string{target, resolveExportsSubpath(pkg.typesExports, sub)}
			if !pkg.hasExports || (target == "" && sub == "") {
				if sub == "" {
					paths = append(paths, pkg.types, pkg.main, "index")
				} else {
					paths = append(paths, sub)
				}
			}
			for _, target := range paths {
				// Never let manifest paths bind another package/repository.
				if target == "" || path.IsAbs(target) || hasDotDotSegment(target) {
					continue
				}
				candidate := targets[pkg.dir]
				candidate.Entries = append(candidate.Entries, path.Join(pkg.dir, target))
				targets[pkg.dir] = candidate
			}
		}
		return targets
	}
	var digest [sha256.Size]byte
	h.Sum(digest[:0])
	snap := &npmPackageSnapshot{
		revision:       revision,
		roots:          roots,
		workspaces:     workspaces,
		files:          files,
		stampedAt:      stampedAt,
		manifestDigest: digest,
		lookup:         lookup,
		repoPackages:   repoPackages,
	}
	mi.npmPackageCache = snap
	if prior != nil && prior.revision == snap.revision &&
		maps.Equal(prior.roots, snap.roots) &&
		maps.Equal(prior.workspaces, snap.workspaces) &&
		prior.manifestDigest == snap.manifestDigest {
		mi.npmRequireChecked.CompareAndSwap(prior, snap)
	}
	return snap
}

// declaredNpmExports retains entry keys independently of supported conditions.
// Values are matcher markers, not paths, so wildcard substitution leaves them intact.
func declaredNpmExports(raw json.RawMessage) map[string]string {
	var asString string
	if json.Unmarshal(raw, &asString) == nil && hasPackageExports(raw) {
		return map[string]string{".": "declared"}
	}
	if npmExportsArrayRoot(raw).isArray {
		return map[string]string{".": "declared"}
	}
	var entries map[string]json.RawMessage
	if json.Unmarshal(raw, &entries) != nil {
		return nil
	}
	if !hasSubpathKeys(entries) {
		return map[string]string{".": "declared"}
	}
	declared := make(map[string]string, len(entries))
	for key, target := range entries {
		declared[key] = "declared"
		if bytes.Equal(bytes.TrimSpace(target), []byte("null")) {
			declared[key] = "blocked"
		}
	}
	return declared
}

// hasPackageExports reports whether package.json declares exports. Node treats
// a null exports field like an absent one and falls back to main.
func hasPackageExports(raw json.RawMessage) bool {
	s := bytes.TrimSpace(raw)
	return len(s) > 0 && !bytes.Equal(s, []byte("null"))
}

// npmArrayRoot describes a top-level exports array, which Node reads as an
// ordered list of root targets.
type npmArrayRoot struct {
	isArray bool
	target  string // first supported target, "" when none
	blocked bool   // no item names a target, not even an unsupported one
}

// npmExportsArrayRoot picks the first supported target of a top-level exports
// array, as Node does before it checks the filesystem. Nested arrays are
// searched in order; items that are not "./" paths are skipped. When no item
// is supported but some item has only conditions the indexer does not read,
// the root is neither targeted nor blocked, so legacy candidates apply.
func npmExportsArrayRoot(raw json.RawMessage) npmArrayRoot {
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil || items == nil {
		return npmArrayRoot{}
	}
	target, unsupported := firstNpmArrayTarget(items)
	return npmArrayRoot{isArray: true, target: target, blocked: target == "" && !unsupported}
}

func firstNpmArrayTarget(items []json.RawMessage) (target string, unsupported bool) {
	for _, item := range items {
		var nested []json.RawMessage
		if json.Unmarshal(item, &nested) == nil && nested != nil {
			t, u := firstNpmArrayTarget(nested)
			if t != "" {
				return t, false
			}
			unsupported = unsupported || u
			continue
		}
		var conditions map[string]json.RawMessage
		isObject := json.Unmarshal(item, &conditions) == nil && conditions != nil
		if t := pickConditionalTarget(item); strings.HasPrefix(t, "./") {
			return t, false
		}
		// Only conditions the indexer cannot read leave the root to legacy
		// candidates; a recognized condition with a null or invalid target
		// resolves to nothing, as in Node.
		if isObject && !hasRecognizedNpmCondition(conditions) {
			unsupported = true
		}
	}
	return "", unsupported
}

// hasRecognizedNpmCondition reports whether a conditional exports object
// names a condition pickConditionalTarget reads.
func hasRecognizedNpmCondition(conditions map[string]json.RawMessage) bool {
	_, imp := conditions["import"]
	_, def := conditions["default"]
	return imp || def
}

// npmTypesExportTargets keeps declaration-file alternatives separate from the
// runtime target. The resolver tries them only after the runtime file misses.
func npmTypesExportTargets(raw json.RawMessage) map[string]string {
	var entries map[string]json.RawMessage
	if json.Unmarshal(raw, &entries) != nil || entries == nil {
		return nil
	}
	if !hasSubpathKeys(entries) {
		return map[string]string{".": npmTypesCondition(raw)}
	}
	targets := make(map[string]string, len(entries))
	for key, value := range entries {
		targets[key] = npmTypesCondition(value)
	}
	return targets
}

func npmTypesCondition(raw json.RawMessage) string {
	var conditions map[string]json.RawMessage
	if json.Unmarshal(raw, &conditions) != nil {
		return ""
	}
	if target := pickConditionalTarget(conditions["types"]); target != "" {
		return target
	}
	for _, condition := range []string{"import", "default"} {
		if target := npmTypesCondition(conditions[condition]); target != "" {
			return target
		}
	}
	return ""
}
