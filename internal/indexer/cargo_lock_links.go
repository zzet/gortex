package indexer

import (
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/modules"
)

// Cargo manifest → Cargo.lock linking.
//
// The TOML extractor indexes every Cargo.lock as file-owned package
// entries. This pass adds, per workspace, an EdgeReferences edge
// from each manifest's existing dependency node (its TOML pair node
// inside a dependency table, dependency subtable node, or block
// table node) to the exact lock entry the lock proves for that
// declaration — via the manifest package's own lock entry, never a
// name-only guess, and never another workspace's lock (a
// member-local lock beside a claimed member is an orphan and is
// ignored). Generic root-manifest module artifacts are untouched;
// this pass only owns these references edges, and only inside the
// workspace being refreshed.
//
// Group files once for a cold index. On a save, visit the touched
// manifests. For workspace changes also visit literal members, indexed
// packages matching globs, and previously linked manifests (including
// those which just left the workspace).
// Manifest sources, parsed manifests, and lock parses are cached
// for the duration of one refresh.
func (idx *Indexer) refreshAllCargoLinks() {
	if idx == nil || idx.rootPath == "" || !idx.config.Coverage.IsEnabled("modules") {
		return
	}
	cache := newCargoRefreshCache()
	group := idx.groupCargoFiles()
	for _, dir := range group.lockDirs {
		idx.refreshCargoLinksForRoot(dir, group, nil, nil, cache)
	}
}

// cargoTouchedRoots is the workspace-root resolution of one change
// set: every affected root, which of them had their lock touched,
// which had their root manifest touched, and the touched manifests.
type cargoTouchedRoots struct {
	roots       map[string]struct{}
	rootTouched map[string]struct{}
	lockTouched map[string]struct{}
	manifests   []string
}

func (idx *Indexer) cargoRootsForTouched(files []string, cache *cargoRefreshCache) cargoTouchedRoots {
	out := cargoTouchedRoots{
		roots:       make(map[string]struct{}),
		rootTouched: make(map[string]struct{}),
		lockTouched: make(map[string]struct{}),
	}
	for _, rel := range idx.cargoTouchedRels(files) {
		switch path.Base(rel) {
		case "Cargo.lock":
			dir := path.Dir(rel)
			manifestRel := cargoJoin(dir, "Cargo.toml")
			if idx.graph.GetNode(idx.prefixPath(manifestRel)) == nil {
				continue // a lock with no indexed manifest proves nothing
			}
			root := idx.cargoRootDirForManifest(manifestRel, cache)
			out.roots[root] = struct{}{}
			out.lockTouched[root] = struct{}{}
		case "Cargo.toml":
			root := idx.cargoRootDirForManifest(rel, cache)
			out.roots[root] = struct{}{}
			if path.Dir(rel) == root {
				out.rootTouched[root] = struct{}{}
			}
			out.manifests = append(out.manifests, rel)
		}
	}
	return out
}

// beginCargoLinkRefresh names previously linked manifests before lock
// eviction can remove their incoming targets. On a membership change we
// also need the old links to discover members that left this workspace.
func (idx *Indexer) beginCargoLinkRefresh(files []string) func() {
	if idx.rootPath == "" || !idx.config.Coverage.IsEnabled("modules") {
		return func() {}
	}
	resolved := idx.cargoRootsForTouched(files, newCargoRefreshCache())
	// A member-only edit evicts its links before the refresh runs. Guard
	// both endpoints across that gap, even without a membership change.
	paths := make([]string, 0, len(resolved.manifests)+len(resolved.roots))
	for _, rel := range resolved.manifests {
		paths = append(paths, idx.prefixPath(rel))
	}
	for root := range resolved.roots {
		paths = append(paths, idx.prefixPath(cargoJoin(root, "Cargo.lock")))
		_, lock := resolved.lockTouched[root]
		_, manifest := resolved.rootTouched[root]
		if !lock && !manifest {
			continue
		}
		previous := idx.previousCargoLinkManifests(root)
		if len(previous) == 0 {
			continue
		}
		if idx.cargoPreviousLinks == nil {
			idx.cargoPreviousLinks = make(map[string][]string)
		}
		idx.cargoPreviousLinks[root] = previous
		for _, rel := range previous {
			paths = append(paths, idx.prefixPath(rel))
		}
	}
	end := idx.beginCargoReplace(paths)
	return func() {
		idx.cargoPreviousLinks = nil
		end()
	}
}

// Fresh relation reads check the structural window, while attribution
// checks per-file epochs. Keep both active for the same set of files.
func (idx *Indexer) beginCargoReplace(paths []string) func() {
	if len(paths) == 0 {
		return func() {} // begin() with no paths would block every file
	}
	end := idx.structuralReplace.begin(paths...)
	endFiles := idx.structuralReplace.beginFiles(paths)
	return func() {
		endFiles()
		end()
	}
}

func (idx *Indexer) refreshCargoLinksForTouched(files []string) {
	if idx == nil || idx.rootPath == "" || !idx.config.Coverage.IsEnabled("modules") {
		return
	}
	cache := newCargoRefreshCache()
	resolved := idx.cargoRootsForTouched(files, cache)
	roots := resolved.roots
	if len(roots) == 0 {
		return
	}
	if len(resolved.rootTouched) > 0 {
		// A root manifest touch can re-root its former members
		// (membership edits): their new roots need a refresh too.
		// Former members come from the pre-captured previous links.
		for root := range resolved.rootTouched {
			for _, rel := range idx.cargoPreviousLinks[root] {
				roots[idx.cargoRootDirForManifest(rel, cache)] = struct{}{}
			}
		}
	}
	var packages *cargoFileGroup
	for root := range roots {
		_, lock := resolved.lockTouched[root]
		_, manifest := resolved.rootTouched[root]
		var group *cargoFileGroup
		candidates := resolved.manifests
		if lock || manifest {
			rel := cargoJoin(root, "Cargo.toml")
			parsed := cache.parsed(idx, rel, cache.read(idx, rel))
			for _, pattern := range parsed.Info.Members {
				if strings.ContainsAny(pattern, "*?[") {
					// An existing lock can start resolving a previously
					// unlinked member too. Prior links alone are not a census.
					if packages == nil {
						packages = idx.indexedCargoPackages()
					}
					group = packages
					break
				}
				if pattern == "." || !filepath.IsLocal(pattern) {
					continue
				}
				member := path.Join(root, pattern, "Cargo.toml")
				if idx.graph.GetNode(idx.prefixPath(member)) != nil {
					candidates = append(candidates, member)
				}
			}
		}
		idx.refreshCargoLinksForRoot(root, group, candidates, idx.cargoPreviousLinks[root], cache)
	}
}

// Probe TOML package declarations by indexed name, not every file ID
// in the repository. cargoCandidates restricts them to the touched subtree
// before any manifest is read; the workspace itself can be virtual.
func (idx *Indexer) indexedCargoPackages() *cargoFileGroup {
	group := &cargoFileGroup{manifestsByDir: make(map[string][]string)}
	for _, key := range []string{"[package]", "package.name", "package"} {
		for _, n := range idx.graph.FindNodesByNameInRepo(key, idx.repoPrefix) {
			if n.RepoPrefix != idx.repoPrefix || n.Language != "toml" || path.Base(n.FilePath) != "Cargo.toml" {
				continue
			}
			rel := idx.relFromGraphPath(n.FilePath)
			dir := path.Dir(rel)
			group.manifestsByDir[dir] = append(group.manifestsByDir[dir], rel)
		}
	}
	return group
}

// refreshCargoLinksForGraphPaths runs the touched refresh for graph
// paths a committing batch just wrote, marking the batch so the
// batch-end fallback does not repeat the work.
func (idx *Indexer) refreshCargoLinksForGraphPaths(paths []string) {
	var files []string
	for _, p := range paths {
		switch path.Base(filepath.ToSlash(p)) {
		case "Cargo.toml", "Cargo.lock":
			files = append(files, p)
		}
	}
	if len(files) == 0 {
		return
	}
	idx.cargoLinksRefreshed = true
	idx.refreshCargoLinksForTouched(files)
}

func cargoFileTouched(files []string) bool {
	for _, f := range files {
		switch path.Base(filepath.ToSlash(f)) {
		case "Cargo.toml", "Cargo.lock":
			return true
		}
	}
	return false
}

// cargoTouchedRels reduces change-set paths (absolute, relative, or
// graph spellings) to repo-relative Cargo manifest/lock paths.
func (idx *Indexer) cargoTouchedRels(files []string) []string {
	seen := make(map[string]struct{})
	var out []string
	for _, f := range files {
		rel := filepath.ToSlash(f)
		if absRel, err := filepath.Rel(idx.rootPath, f); err == nil && !strings.HasPrefix(absRel, "..") {
			rel = filepath.ToSlash(absRel)
		} else if strings.Contains(rel, "/") {
			rel = idx.relFromGraphPath(rel)
		}
		switch path.Base(rel) {
		case "Cargo.toml", "Cargo.lock":
		default:
			continue
		}
		if _, dup := seen[rel]; dup {
			continue
		}
		seen[rel] = struct{}{}
		out = append(out, rel)
	}
	sort.Strings(out)
	return out
}

// cargoRootDirForManifest finds the workspace root directory of the
// manifest at rel by walking ancestor directories with scoped graph
// lookups (`<dir>/Cargo.toml` nodes) plus reads of just those
// manifests. A manifest rooting its own workspace, or claimed by
// none, is its own root.
func (idx *Indexer) cargoRootDirForManifest(rel string, cache *cargoRefreshCache) string {
	src := cache.read(idx, rel)
	if src == nil {
		return path.Dir(rel)
	}
	return idx.cargoRootDirForManifestSrc(rel, src, cache)
}

func (idx *Indexer) cargoRootDirForManifestSrc(rel string, src []byte, cache *cargoRefreshCache) string {
	dir := path.Dir(rel)
	if cache.parsed(idx, rel, src).Info.HasWorkspace {
		return dir
	}
	for anc := path.Dir(dir); ; anc = path.Dir(anc) {
		ancRel := cargoJoin(anc, "Cargo.toml")
		if idx.graph.GetNode(idx.prefixPath(ancRel)) != nil {
			if asrc := cache.read(idx, ancRel); asrc != nil {
				info := cache.parsed(idx, ancRel, asrc).Info
				if info.HasWorkspace && modules.CargoWorkspaceClaims(info, cargoRelDir(anc, dir)) {
					return anc
				}
			}
		}
		if anc == "." {
			return dir
		}
	}
}

// previousCargoLinkManifests returns the manifests whose dependency
// nodes currently reference this workspace lock's entries — the
// previous members, found from the lock entries' own in-edges
// without enumerating the repository. Entry IDs come from the
// graph's lock nodes, so the read is valid before a batch replaces
// the lock (no disk re-parse of the new lockfile is involved).
func (idx *Indexer) previousCargoLinkManifests(rootDir string) []string {
	lockGraphPath := idx.prefixPath(cargoJoin(rootDir, "Cargo.lock"))
	var entryIDs []string
	for _, n := range idx.graph.GetFileNodes(lockGraphPath) {
		if n != nil && strings.Contains(n.ID, "::package:") {
			entryIDs = append(entryIDs, n.ID)
		}
	}
	if len(entryIDs) == 0 {
		return nil
	}
	seen := make(map[string]struct{})
	var out []string
	for _, edges := range graph.InEdgesByNodeIDsOfKinds(idx.graph, entryIDs, []graph.EdgeKind{graph.EdgeReferences}) {
		for _, e := range edges {
			if path.Base(e.FilePath) != "Cargo.toml" {
				continue
			}
			rel := idx.relFromGraphPath(e.FilePath)
			if _, dup := seen[rel]; !dup {
				seen[rel] = struct{}{}
				out = append(out, rel)
			}
		}
	}
	sort.Strings(out)
	return out
}

// refreshCargoLinksForRoot re-derives one workspace's manifest → lock
// references edges. group (cold or glob expansion) supplies
// candidate manifests grouped once under the root;
// otherwise scoped evidence supplies them (touched manifests plus
// previous-link manifests). Membership is each candidate's own
// workspace root (ancestor claims, nearest first), so a candidate
// from another workspace in the same batch is never claimed here.
func (idx *Indexer) refreshCargoLinksForRoot(rootDir string, group *cargoFileGroup, touched, previous []string, cache *cargoRefreshCache) {
	rootRel := cargoJoin(rootDir, "Cargo.toml")
	// Orphan guard: a lock beside a manifest another workspace
	// claims is not authoritative for that manifest.
	if idx.graph.GetNode(idx.prefixPath(rootRel)) != nil && idx.cargoRootDirForManifest(rootRel, cache) != rootDir {
		return
	}

	lockRel := cargoJoin(rootDir, "Cargo.lock")
	lockGraphPath := idx.prefixPath(lockRel)
	entryPrefix := lockGraphPath + "::package:"

	var lockIndex *modules.CargoLockIndex
	var entryIDs []string
	if idx.graph.GetNode(lockGraphPath) != nil {
		if pkgs := cache.lockPackages(idx, lockRel); len(pkgs) > 0 {
			lockIndex = modules.NewCargoLockIndex(pkgs)
			entryIDs = modules.CargoLockEntryIDs(lockGraphPath, pkgs)
			indexed := idx.graph.GetNodesByIDs(entryIDs)
			for i, id := range entryIDs {
				if indexed[id] == nil {
					entryIDs[i] = ""
				}
			}
		}
	}

	rootParsed := cache.parsed(idx, rootRel, cache.read(idx, rootRel))

	// Collect one delta per workspace. The two bulk operations are
	// separate store writes, under the same per-manifest reader gate.
	var removals, additions []*graph.Edge
	var affected []string
	noteDelta := func(member cargoMemberInfo, rem, add []*graph.Edge) {
		if len(rem) == 0 && len(add) == 0 {
			return
		}
		removals = append(removals, rem...)
		additions = append(additions, add...)
		affected = append(affected, idx.prefixPath(member.rel))
	}
	for _, cand := range idx.cargoCandidates(rootDir, group, touched, previous) {
		src := cache.read(idx, cand.rel)
		if src == nil {
			continue
		}
		member := cargoMemberInfo{rel: cand.rel, src: src, parsed: cache.parsed(idx, cand.rel, src)}
		switch {
		case idx.cargoRootDirForManifestSrc(cand.rel, src, cache) == rootDir:
			rem, add := idx.computeCargoLinkDelta(member, rootParsed, lockIndex, entryIDs, entryPrefix, true)
			noteDelta(member, rem, add)
		case cand.previous || cand.grouped:
			// Departed member (or a grouped candidate this root
			// does not claim): reconcile stale links to this lock
			// away. Removal-only is prefix-scoped to this lock, so
			// a nested workspace's own links are a no-op here.
			rem, _ := idx.computeCargoLinkDelta(member, rootParsed, nil, nil, entryPrefix, false)
			noteDelta(member, rem, nil)
		default:
			// A touched manifest of another workspace: not this
			// refresh's candidate, whatever its patterns match.
			continue
		}
	}
	if len(removals) == 0 && len(additions) == 0 {
		return
	}
	defer idx.beginCargoReplace(append(affected, lockGraphPath))()
	graph.RemoveEdgesExact(idx.graph, removals)
	if len(additions) != 0 {
		idx.graph.AddBatch(nil, additions)
	}
}

// cargoCandidate is one manifest a root refresh may consider, with
// its provenance: grouped candidates were enumerated under the
// root, previous candidates linked this lock before the batch.
type cargoCandidate struct {
	rel      string
	previous bool
	grouped  bool
}

func (idx *Indexer) cargoCandidates(rootDir string, group *cargoFileGroup, touched, previous []string) []cargoCandidate {
	byRel := make(map[string]*cargoCandidate)
	add := func(rel string, prev, grouped bool) {
		c, ok := byRel[rel]
		if !ok {
			c = &cargoCandidate{rel: rel}
			byRel[rel] = c
		}
		c.previous = c.previous || prev
		c.grouped = c.grouped || grouped
	}
	if group != nil {
		for dir, rels := range group.manifestsByDir {
			if rootDir != "." && dir != rootDir && !strings.HasPrefix(dir, rootDir+"/") {
				continue
			}
			for _, rel := range rels {
				add(rel, false, true)
			}
		}
	}
	for _, rel := range touched {
		add(rel, false, false)
	}
	for _, rel := range previous {
		add(rel, true, false)
	}
	add(cargoJoin(rootDir, "Cargo.toml"), false, false)
	out := make([]cargoCandidate, 0, len(byRel))
	for _, c := range byRel {
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].rel < out[j].rel })
	return out
}

// cargoMemberInfo is one candidate manifest of the workspace being
// refreshed, with its source and cached parse.
type cargoMemberInfo struct {
	rel    string // repo-relative slash path
	src    []byte
	parsed *modules.CargoParsedManifest
}

// computeCargoLinkDelta returns the edges to remove and add for one
// manifest, without writing anything. Member manifests clear any
// lock-entry references (a membership change may have moved them
// between locks); non-members clear only this lock's entry prefix
// (departed-member reconciliation). With no lock index it is
// removal only: departed members, dissolved locks, removed
// declarations.
func (idx *Indexer) computeCargoLinkDelta(member cargoMemberInfo, rootParsed *modules.CargoParsedManifest, lockIndex *modules.CargoLockIndex, entryIDs []string, entryPrefix string, isMember bool) (removals, additions []*graph.Edge) {
	rawDecls := member.parsed.Decls
	expanded := modules.ExpandCargoInheritedDeps(append([]modules.CargoDepDecl(nil), rawDecls...), cargoRootWorkspaceDeps(member.parsed, rootParsed))
	removalDecls := append(append([]modules.CargoDepDecl(nil), rawDecls...), expanded...)

	manifestGraphPath := idx.prefixPath(member.rel)
	fileNodes := idx.graph.GetFileNodes(manifestGraphPath)
	ranges := cargoDepTableRanges(member.src)

	anchors := cargoDepNodeIDsFor(fileNodes, removalDecls, ranges)
	for _, edges := range graph.OutEdgesByNodeIDsOfKinds(idx.graph, anchors, []graph.EdgeKind{graph.EdgeReferences}) {
		for _, e := range edges {
			stale := strings.Contains(e.To, "::package:")
			if !isMember {
				stale = strings.HasPrefix(e.To, entryPrefix)
			}
			if stale {
				removals = append(removals, e)
			}
		}
	}
	if lockIndex == nil {
		return removals, nil
	}
	resolved := modules.ResolveCargoDepsParsed(member.parsed, rootParsed, lockIndex)
	for _, r := range resolved {
		for _, from := range cargoDepNodesFor(fileNodes, r.Decl, ranges) {
			to := entryIDs[r.LockIndex]
			if to == "" {
				continue
			}
			additions = append(additions, &graph.Edge{
				From:            from,
				To:              to,
				Kind:            graph.EdgeReferences,
				FilePath:        manifestGraphPath,
				Origin:          graph.OriginASTResolved,
				Confidence:      1,
				ConfidenceLabel: "EXTRACTED",
			})
		}
	}
	return filterUnchangedCargoEdges(removals, additions)
}

// Subtract the intersection using only live edges: a link already
// evicted with the old lock still needs to be added. Two declarations
// sharing an anchor can also propose the same addition.
func filterUnchangedCargoEdges(removals, additions []*graph.Edge) ([]*graph.Edge, []*graph.Edge) {
	if len(additions) == 0 || len(removals) == 0 && len(additions) == 1 {
		return removals, additions
	}
	type key struct {
		from, to string
		kind     graph.EdgeKind
	}
	id := func(e *graph.Edge) key { return key{e.From, e.To, e.Kind} }
	wanted := make(map[key]bool, len(additions))
	for _, e := range additions {
		wanted[id(e)] = true
	}
	remove := removals[:0]
	for _, e := range removals {
		k := id(e)
		if _, keep := wanted[k]; keep {
			wanted[k] = false
		} else {
			remove = append(remove, e)
		}
	}
	add := additions[:0]
	for _, e := range additions {
		if k := id(e); wanted[k] {
			add = append(add, e)
			delete(wanted, k)
		}
	}
	return remove, add
}

func cargoRootWorkspaceDeps(parsed, rootParsed *modules.CargoParsedManifest) map[string]modules.CargoDepDecl {
	if rootParsed != nil {
		return rootParsed.WorkspaceDeps
	}
	return parsed.WorkspaceDeps
}

// cargoDepNodeIDsFor returns every visible dependency node of the
// manifest that a declaration could hang from (removal set).
func cargoDepNodeIDsFor(fileNodes []*graph.Node, decls []modules.CargoDepDecl, ranges map[string][]cargoLineRange) []string {
	seen := make(map[string]struct{})
	var out []string
	add := func(id string) {
		if _, dup := seen[id]; !dup {
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	for _, d := range decls {
		for _, id := range cargoDepNodesFor(fileNodes, d, ranges) {
			add(id)
		}
	}
	// Block tables are removal targets even when no current
	// declaration maps to them (removed declarations).
	for _, n := range fileNodes {
		if n == nil || n.Kind != graph.KindType {
			continue
		}
		switch n.Name {
		case "[dependencies]", "[dev-dependencies]", "[build-dependencies]":
			add(n.ID)
		}
	}
	sort.Strings(out)
	return out
}

// cargoDepNodesFor returns the visible dependency node IDs a
// declaration hangs from: its pair node(s) inside a dependency
// table of the declaration's kind when present, else its
// dependency subtable node (`[dependencies.serde]`,
// target-specific forms included), else the block table node.
// Pair IDs are file-wide (first key wins), so a pair outside the
// declaration's own kind of dependency table ([features],
// [workspace.dependencies], or the wrong block) never anchors.
func cargoDepNodesFor(fileNodes []*graph.Node, d modules.CargoDepDecl, ranges map[string][]cargoLineRange) []string {
	block := cargoDepTableName(d.Kind)
	kindRanges := ranges[d.Kind]
	var pairs, subtables, tables []string
	for _, n := range fileNodes {
		if n == nil {
			continue
		}
		if (strings.HasSuffix(n.ID, "::"+d.Key) || strings.HasSuffix(n.ID, "::"+d.Key+".workspace") ||
			strings.HasSuffix(n.ID, "::"+d.Key+".")) && cargoLineInRanges(n.StartLine, kindRanges) {
			pairs = append(pairs, n.ID)
			continue
		}
		if n.Kind != graph.KindType {
			continue
		}
		if n.Name == "["+block+"]" {
			tables = append(tables, n.ID)
			continue
		}
		if n.Name == "["+block+"."+d.Key+"]" ||
			(strings.HasPrefix(n.Name, "[target.") && strings.HasSuffix(n.Name, "."+block+"."+d.Key+"]")) {
			subtables = append(subtables, n.ID)
		}
	}
	out := pairs
	if len(out) == 0 {
		out = subtables
	}
	if len(out) == 0 {
		out = tables
	}
	sort.Strings(out)
	return out
}

func cargoDepTableName(kind string) string {
	switch kind {
	case "dev":
		return "dev-dependencies"
	case "build":
		return "build-dependencies"
	default:
		return "dependencies"
	}
}

// cargoLineRange is a 1-based inclusive span of table body lines
// (header line excluded, next header excluded).
type cargoLineRange struct{ lo, hi int }

// cargoDepTableRanges returns the body spans of every dependency
// table in src, keyed by declaration kind ("", "dev", "build").
// Subtables and target-specific forms count toward their block's
// kind; [workspace.dependencies] never counts.
func cargoDepTableRanges(src []byte) map[string][]cargoLineRange {
	lines := strings.Split(string(src), "\n")
	type header struct {
		line int
		kind string
		dep  bool
	}
	var headers []header
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "[") {
			continue
		}
		end := strings.Index(trimmed, "]")
		if end < 0 {
			continue
		}
		name := strings.TrimSpace(trimmed[1:end])
		name = strings.TrimPrefix(name, "[")
		kind, dep := cargoDepTableKind(name)
		headers = append(headers, header{line: i + 1, kind: kind, dep: dep})
	}
	ranges := make(map[string][]cargoLineRange)
	for i, h := range headers {
		if !h.dep {
			continue
		}
		hi := len(lines)
		if i+1 < len(headers) {
			hi = headers[i+1].line - 1
		}
		ranges[h.kind] = append(ranges[h.kind], cargoLineRange{lo: h.line, hi: hi})
	}
	return ranges
}

// cargoDepTableKind classifies a table header name by the
// dependency block it belongs to, longest block name first so
// dev-/build-dependencies win over the plain block.
func cargoDepTableKind(name string) (string, bool) {
	if name == "workspace" || strings.HasPrefix(name, "workspace.") {
		return "", false
	}
	for _, block := range []struct{ name, kind string }{
		{"dev-dependencies", "dev"},
		{"dev_dependencies", "dev"},
		{"build-dependencies", "build"},
		{"dependencies", ""},
	} {
		if name == block.name || strings.HasPrefix(name, block.name+".") ||
			strings.Contains(name, "."+block.name+".") || strings.HasSuffix(name, "."+block.name) {
			return block.kind, true
		}
	}
	return "", false
}

func cargoLineInRanges(line int, ranges []cargoLineRange) bool {
	for _, r := range ranges {
		if line > r.lo && line <= r.hi {
			return true
		}
	}
	return false
}

// cargoFileGroup is the cold grouping of indexed Cargo files by
// directory, built with one enumeration whose candidates are
// filtered on the ID string before any node is hydrated.
type cargoFileGroup struct {
	manifestsByDir map[string][]string
	lockDirs       []string
}

func (idx *Indexer) groupCargoFiles() *cargoFileGroup {
	ids := graph.ReadRepoNodeIDsByKinds(idx.graph, []string{idx.repoPrefix}, []graph.NodeKind{graph.KindFile})
	var candidateIDs []string
	relByID := make(map[string]string)
	for _, id := range ids {
		rel := filepath.ToSlash(idx.relFromGraphPath(id))
		switch path.Base(rel) {
		case "Cargo.toml", "Cargo.lock":
			candidateIDs = append(candidateIDs, id)
			relByID[id] = rel
		}
	}
	group := &cargoFileGroup{manifestsByDir: make(map[string][]string)}
	lockSeen := make(map[string]struct{})
	for _, n := range idx.graph.GetNodesByIDs(candidateIDs) {
		if n == nil || n.Kind != graph.KindFile {
			continue
		}
		rel := relByID[n.ID]
		switch path.Base(rel) {
		case "Cargo.toml":
			dir := path.Dir(rel)
			group.manifestsByDir[dir] = append(group.manifestsByDir[dir], rel)
		case "Cargo.lock":
			dir := path.Dir(rel)
			if _, dup := lockSeen[dir]; !dup {
				lockSeen[dir] = struct{}{}
				group.lockDirs = append(group.lockDirs, dir)
			}
		}
	}
	for dir := range group.manifestsByDir {
		sort.Strings(group.manifestsByDir[dir])
	}
	sort.Strings(group.lockDirs)
	return group
}

// cargoRefreshCache memoizes manifest sources, their parses, and
// lock parses for one refresh, so a workspace's root manifest and
// lock are read and parsed once however many members consult them.
type cargoRefreshCache struct {
	srcs            map[string][]byte
	srcOK           map[string]bool
	parsedManifests map[string]*modules.CargoParsedManifest
	locks           map[string][]modules.CargoLockPackage
}

func newCargoRefreshCache() *cargoRefreshCache {
	return &cargoRefreshCache{
		srcs:            make(map[string][]byte),
		srcOK:           make(map[string]bool),
		parsedManifests: make(map[string]*modules.CargoParsedManifest),
		locks:           make(map[string][]modules.CargoLockPackage),
	}
}

func (c *cargoRefreshCache) read(idx *Indexer, rel string) []byte {
	if c.srcOK[rel] {
		return c.srcs[rel]
	}
	src, err := idx.readModuleManifest(rel)
	c.srcOK[rel] = true
	if err == nil {
		c.srcs[rel] = src
	}
	return c.srcs[rel]
}

func (c *cargoRefreshCache) parsed(idx *Indexer, rel string, src []byte) *modules.CargoParsedManifest {
	if p, ok := c.parsedManifests[rel]; ok {
		return p
	}
	p := modules.ParseCargoManifest(src)
	c.parsedManifests[rel] = &p
	return &p
}

func (c *cargoRefreshCache) lockPackages(idx *Indexer, lockRel string) []modules.CargoLockPackage {
	if pkgs, ok := c.locks[lockRel]; ok {
		return pkgs
	}
	var pkgs []modules.CargoLockPackage
	if src := c.read(idx, lockRel); src != nil {
		pkgs = modules.ParseCargoLock(src)
	}
	c.locks[lockRel] = pkgs
	return pkgs
}

// relFromGraphPath strips this repo's prefix from a graph file path.
func (idx *Indexer) relFromGraphPath(p string) string {
	p = filepath.ToSlash(p)
	if idx.repoPrefix != "" {
		if rel, ok := strings.CutPrefix(p, idx.repoPrefix+"/"); ok {
			return rel
		}
	}
	return p
}

func cargoJoin(dir, base string) string {
	if dir == "." {
		return base
	}
	return dir + "/" + base
}

func cargoRelDir(rootDir, dir string) string {
	if rootDir == "." {
		return dir
	}
	if rel, ok := strings.CutPrefix(dir, rootDir+"/"); ok {
		return rel
	}
	return dir
}
