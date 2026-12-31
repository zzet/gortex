// Package artifacts materialises the `.gortex.yaml::artifacts`
// manifest — non-code knowledge files such as DB schemas, API specs,
// infra configs, and architecture docs — into first-class
// KindArtifact graph nodes linked by EdgeReferences to the symbols
// they mention.
//
// Artifacts are the structured slice of "context" the import graph
// never sees: the OpenAPI spec a handler implements, the SQL schema a
// model mirrors, the ADR that explains why a package exists. Tracking
// them as graph nodes lets an agent pull the right spec alongside the
// code via search_artifacts / get_artifact.
package artifacts

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/pathguard"
)

// minRefTokenLen is the shortest symbol name considered for reference
// matching. Shorter identifiers ("ID", "Get", "New") collide with
// ordinary prose and would link an artifact to half the graph.
const minRefTokenLen = 4

// shortOrdinaryNameMaxLen is the longest ordinary lowercase word (see
// isOrdinaryWord) that still counts as "short" for evidence purposes:
// words up to five letters ("value", "state", "from", "read") are
// everyday vocabulary that documents backtick while discussing other
// systems, so a sole candidate needs real evidence tying the mention to
// it. Longer ordinary words are distinctive enough to trust backticks.
const shortOrdinaryNameMaxLen = 5

// maxScanBytes caps how much of a file is scanned for symbol
// references. The content hash still covers the whole file.
const maxScanBytes = 1 << 20 // 1 MiB

// maxRefsPerArtifact bounds the EdgeReferences fan-out of one
// artifact so a schema naming hundreds of types stays navigable.
const maxRefsPerArtifact = 200

// Artifact is one materialised knowledge file.
type Artifact struct {
	ID          string   `json:"id"`           // graph node ID — artifact::<path>
	Path        string   `json:"path"`         // repo-relative file path
	Name        string   `json:"name"`         // display name
	Kind        string   `json:"kind"`         // schema | api | infra | doc
	ContentHash string   `json:"content_hash"` // sha256 hex of the file
	Size        int      `json:"size"`         // byte length
	References  []string `json:"references"`   // symbol node IDs the artifact mentions
}

// Materialize reads the configured artifact files under root, builds
// KindArtifact nodes, and links each to the symbols it mentions via
// EdgeReferences. Returns the artifacts materialised, sorted by path.
//
// repoPrefix scopes node IDs / paths in a multi-repo graph; pass ""
// for a single-repo graph. Best-effort — missing or unreadable files
// are skipped rather than failing the whole pass.
func Materialize(g graph.Store, root string, entries []config.ArtifactEntry, repoPrefix string) []Artifact {
	if g == nil || root == "" || len(entries) == 0 {
		return nil
	}
	nameIndex := buildSymbolIndex(g, repoPrefix)

	seen := make(map[string]bool)
	var out []Artifact
	for _, entry := range entries {
		for _, rel := range expandGlob(root, entry.Path) {
			if seen[rel] {
				continue
			}
			seen[rel] = true
			art, ok := materializeOne(g, root, rel, entry, repoPrefix, nameIndex)
			if ok {
				out = append(out, art)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// materializeOne reads one artifact file and projects it onto the graph.
func materializeOne(g graph.Store, root, rel string, entry config.ArtifactEntry, repoPrefix string, nameIndex map[string][]SymbolInfo) (Artifact, bool) {
	// Re-check confinement at the read itself, not only where the manifest
	// was expanded: an artifact list can also arrive from a persisted index
	// built before this guard existed.
	abs := filepath.Join(root, rel)
	// The whole path is resolved: a directory above the file (schemas/ ->
	// /elsewhere) redirects the read just as a linked file does.
	if pathguard.RealPathEscapes(abs, root) {
		return Artifact{}, false
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return Artifact{}, false
	}
	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])

	kind := strings.TrimSpace(entry.Kind)
	if kind == "" {
		kind = detectKind(rel)
	}
	name := strings.TrimSpace(entry.Name)
	if name == "" {
		name = path.Base(rel)
	}

	graphPath := rel
	if repoPrefix != "" {
		graphPath = repoPrefix + "/" + rel
	}
	nodeID := "artifact::" + graphPath

	refs := scanReferences(data, nameIndex)

	node := &graph.Node{
		ID:         nodeID,
		Kind:       graph.KindArtifact,
		Name:       name,
		FilePath:   graphPath,
		RepoPrefix: repoPrefix,
		Meta: map[string]any{
			"artifact_kind": kind,
			"content_hash":  hash,
			"size":          len(data),
			"title":         name,
		},
	}
	if repoPrefix != "" {
		node.WorkspaceID = repoPrefix
	}
	g.AddNode(node)

	for _, symID := range refs {
		g.AddEdge(&graph.Edge{
			From:     nodeID,
			To:       symID,
			Kind:     graph.EdgeReferences,
			FilePath: graphPath,
			Origin:   graph.OriginTextMatched,
		})
	}

	return Artifact{
		ID:          nodeID,
		Path:        graphPath,
		Name:        name,
		Kind:        kind,
		ContentHash: hash,
		Size:        len(data),
		References:  refs,
	}, true
}

// SymbolInfo is one indexed symbol's disambiguation context: its ID plus
// the owner type (methods only) and declaring file the reference scanner
// needs to choose among same-named declarations.
type SymbolInfo struct {
	ID       string
	Owner    string
	FilePath string
}

// SymbolNameIndex builds a name -> []SymbolInfo index over g for callers that
// scan many texts against one index (e.g. the content -> code linker). An empty
// repoPrefix unions every repo. Exposes buildSymbolIndex's bounded, code-only
// (function / method / type / interface) mapping.
func SymbolNameIndex(g graph.Store, repoPrefix string) map[string][]SymbolInfo {
	return buildSymbolIndex(g, repoPrefix)
}

// SymbolNameIndexForRepos is SymbolNameIndex unioned over several
// repository prefixes — one workspace's repositories, so a workspace-scoped
// caller never sees symbols from other workspaces. An empty set, or a set
// containing "", unions every repo (the legacy SymbolNameIndex(g, "")
// behaviour).
func SymbolNameIndexForRepos(g graph.Store, repoPrefixes map[string]bool) map[string][]SymbolInfo {
	if len(repoPrefixes) == 0 || repoPrefixes[""] {
		return buildSymbolIndex(g, "")
	}
	prefixes := make([]string, 0, len(repoPrefixes))
	for prefix := range repoPrefixes {
		prefixes = append(prefixes, prefix)
	}
	sort.Strings(prefixes)
	index := make(map[string][]SymbolInfo)
	for _, prefix := range prefixes {
		for name, infos := range buildSymbolIndex(g, prefix) {
			index[name] = append(index[name], infos...)
		}
	}
	for name := range index {
		sortSymbolInfos(index[name])
	}
	return index
}

func sortSymbolInfos(infos []SymbolInfo) {
	sort.Slice(infos, func(i, j int) bool { return infos[i].ID < infos[j].ID })
}

// ScanSymbolRefs returns the IDs of the symbols data references under the
// scanner rules (see scanReferences), capped and bounded exactly like the
// artifact reference scanner. Pass an index from SymbolNameIndex.
func ScanSymbolRefs(data []byte, nameIndex map[string][]SymbolInfo) []string {
	return scanReferences(data, nameIndex)
}

// buildSymbolIndex maps every sufficiently-long symbol name to the
// declarations that carry it, scoped to repoPrefix.
func buildSymbolIndex(g graph.Store, repoPrefix string) map[string][]SymbolInfo {
	index := make(map[string][]SymbolInfo)
	for row := range graph.NodeIDNamesByKindsSeq(g, repoPrefix,
		graph.KindFunction, graph.KindMethod, graph.KindType, graph.KindInterface) {
		if len(row.Name) < minRefTokenLen {
			continue
		}
		index[row.Name] = append(index[row.Name], SymbolInfo{
			ID:       row.ID,
			Owner:    symbolOwner(row.QualName, row.Name, row.ID),
			FilePath: row.FilePath,
		})
	}
	// Both in-memory kind buckets and adapter-store fallbacks may yield in a
	// backend-specific order. Sort colliding declarations once so callers see
	// the same deterministic name index as the SQLite ORDER BY path.
	for name := range index {
		sortSymbolInfos(index[name])
	}
	return index
}

// SymbolInfosForFiles builds the name index restricted to the symbols
// declared in filePaths — the save path's counterpart of SymbolNameIndex,
// so a relink after one file changes never scans the whole graph's symbol
// table. Files with no indexable symbols contribute nothing.
func SymbolInfosForFiles(g graph.Store, filePaths []string) map[string][]SymbolInfo {
	if g == nil || len(filePaths) == 0 {
		return nil
	}
	byFile := g.GetFileNodesByPaths(filePaths)
	if len(byFile) == 0 {
		return nil
	}
	index := make(map[string][]SymbolInfo)
	for _, nodes := range byFile {
		for _, n := range nodes {
			if n == nil || len(n.Name) < minRefTokenLen {
				continue
			}
			switch n.Kind {
			case graph.KindFunction, graph.KindMethod, graph.KindType, graph.KindInterface:
			default:
				continue
			}
			index[n.Name] = append(index[n.Name], SymbolInfo{
				ID:       n.ID,
				Owner:    symbolOwner(n.QualName, n.Name, n.ID),
				FilePath: n.FilePath,
			})
		}
	}
	for name := range index {
		sortSymbolInfos(index[name])
	}
	return index
}

// SymbolInfosForNames builds the name index restricted to symbols with
// the given names inside repoPrefixes — the save path's lookup for the
// FULL set of same-named declarations (including files nobody just
// saved), so the shared-name rule judges against every candidate the
// full index would see. An empty repoPrefixes slice, or one containing
// "", unions every repo. Kinds and the length floor match buildSymbolIndex.
func SymbolInfosForNames(g graph.Store, names []string, repoPrefixes []string) map[string][]SymbolInfo {
	if g == nil || len(names) == 0 {
		return nil
	}
	wildcard := len(repoPrefixes) == 0
	scope := make(map[string]bool, len(repoPrefixes))
	for _, prefix := range repoPrefixes {
		if prefix == "" {
			wildcard = true
		}
		scope[prefix] = true
	}
	seen := make(map[string]bool, len(names))
	uniq := make([]string, 0, len(names))
	for _, name := range names {
		if name != "" && !seen[name] {
			seen[name] = true
			uniq = append(uniq, name)
		}
	}
	found := g.FindNodesByNames(uniq)
	index := make(map[string][]SymbolInfo)
	for _, name := range uniq {
		for _, n := range found[name] {
			if n == nil || len(n.Name) < minRefTokenLen {
				continue
			}
			switch n.Kind {
			case graph.KindFunction, graph.KindMethod, graph.KindType, graph.KindInterface:
			default:
				continue
			}
			if !wildcard && !scope[n.RepoPrefix] {
				continue
			}
			index[n.Name] = append(index[n.Name], SymbolInfo{
				ID:       n.ID,
				Owner:    symbolOwner(n.QualName, n.Name, n.ID),
				FilePath: n.FilePath,
			})
		}
	}
	for name := range index {
		sortSymbolInfos(index[name])
	}
	return index
}

// IdentifierTokens splits text into its distinct identifier-shaped tokens
// ([A-Za-z_][A-Za-z0-9_]*) of at least the scanner's length floor, capped
// at the scanner's byte limit. The save path uses it to find candidate
// symbol names in an edited document's text.
func IdentifierTokens(text string) []string {
	if len(text) > maxScanBytes {
		text = text[:maxScanBytes]
	}
	seen := make(map[string]bool)
	var out []string
	start := -1
	flush := func(end int) {
		if start < 0 {
			return
		}
		tok := text[start:end]
		if len(tok) >= minRefTokenLen && !seen[tok] {
			seen[tok] = true
			out = append(out, tok)
		}
		start = -1
	}
	for i := 0; i < len(text); i++ {
		if isIdentByte(text[i]) {
			if start < 0 {
				start = i
			}
		} else {
			flush(i)
		}
	}
	flush(len(text))
	return out
}

// symbolOwner extracts the owning type segment from a qualified name
// ("pkg.Worker.Process" -> "Worker"). The segment before the symbol name
// only counts as an owner when it reads like a type (capitalised), so a
// package prefix ("pkg.ProcessOrder") is not mistaken for one. An empty
// QualName falls back to the ID's tail after "::".
func symbolOwner(qualName, name, id string) string {
	q := strings.ReplaceAll(qualName, "::", ".")
	if q == "" || q == name {
		if tail := id; tail != "" {
			if i := strings.LastIndex(tail, "::"); i >= 0 {
				q = tail[i+2:]
			}
		}
	}
	suffix := "." + name
	if !strings.HasSuffix(q, suffix) {
		return ""
	}
	head := strings.TrimSuffix(q, suffix)
	owner := head
	if i := strings.LastIndex(head, "."); i >= 0 {
		owner = head[i+1:]
	}
	if owner == "" || owner[0] < 'A' || owner[0] > 'Z' {
		return ""
	}
	return owner
}

// scanReferences tokenises artifact content and returns the IDs of the
// symbols it references, capped and sorted. Two prose traps are filtered:
//
//   - An ordinary lowercase word (no underscore, no internal capital, e.g.
//     "each", "from", "state") counts only when the text marks it as code:
//     backticks, a call "name(", or a qualified "Type.name". Names with an
//     underscore or an internal capital count as plain whole tokens.
//   - A short ordinary word (up to shortOrdinaryNameMaxLen letters, e.g.
//     "value") whose only code mark is backticks links its sole candidate
//     only with evidence tying the mention to that declaration: a qualified
//     "Type.name", a call "name(", or a mention of the candidate's owner
//     type or declaring file. Bare backticks around everyday vocabulary
//     usually discuss another system (a C option field `value` is not a
//     Perl method named value), so they link nothing.
//   - A name shared by several symbols links only the declarations whose
//     owner type or declaring file the text also names; with neither, it
//     links nothing rather than guessing.
func scanReferences(data []byte, nameIndex map[string][]SymbolInfo) []string {
	if len(nameIndex) == 0 {
		return nil
	}
	scan := data
	if len(scan) > maxScanBytes {
		scan = scan[:maxScanBytes]
	}
	text := string(scan)
	present := make(map[string]bool)
	matched := make(map[string]bool)
	// qualified and called record the strong code marks per name: a
	// "Type.name" qualification or a "name(" call. Backticks alone are the
	// weak mark — enough for longer names, not for short ordinary words.
	qualified := make(map[string]bool)
	called := make(map[string]bool)
	start := -1
	flush := func(end int) {
		if start < 0 {
			return
		}
		tok := text[start:end]
		present[tok] = true
		if len(tok) >= minRefTokenLen {
			if _, ok := nameIndex[tok]; ok {
				codeMarked := (start > 0 && (text[start-1] == '`' || text[start-1] == '.')) ||
					(end < len(text) && text[end] == '(')
				if codeMarked || !isOrdinaryWord(tok) {
					matched[tok] = true
				}
				if start > 0 && text[start-1] == '.' {
					qualified[tok] = true
				}
				if end < len(text) && text[end] == '(' {
					called[tok] = true
				}
			}
		}
		start = -1
	}
	for i := 0; i < len(text); i++ {
		if isIdentByte(text[i]) {
			if start < 0 {
				start = i
			}
		} else {
			flush(i)
		}
	}
	flush(len(text))
	if len(matched) == 0 {
		return nil
	}
	hits := make(map[string]bool)
	for name := range matched {
		cands := nameIndex[name]
		if len(cands) == 1 {
			cand := cands[0]
			// A short ordinary word needs evidence tying the mention to
			// its sole candidate; bare backticks are not enough.
			if isOrdinaryWord(name) && len(name) <= shortOrdinaryNameMaxLen {
				evidenced := qualified[name] || called[name] ||
					(cand.Owner != "" && present[cand.Owner]) ||
					mentionsFile(text, cand.FilePath)
				if !evidenced {
					continue
				}
			}
			hits[cand.ID] = true
			continue
		}
		for _, cand := range cands {
			if cand.Owner != "" && present[cand.Owner] {
				hits[cand.ID] = true
				continue
			}
			if mentionsFile(text, cand.FilePath) {
				hits[cand.ID] = true
			}
		}
	}
	if len(hits) == 0 {
		return nil
	}
	out := make([]string, 0, len(hits))
	for id := range hits {
		out = append(out, id)
	}
	sort.Strings(out)
	if len(out) > maxRefsPerArtifact {
		out = out[:maxRefsPerArtifact]
	}
	return out
}

func isIdentByte(c byte) bool {
	return c == '_' || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
}

// isOrdinaryWord reports whether tok reads as plain prose: it starts with a
// lowercase letter and carries no underscore and no capital letter.
func isOrdinaryWord(tok string) bool {
	if tok == "" || tok[0] < 'a' || tok[0] > 'z' {
		return false
	}
	for i := 0; i < len(tok); i++ {
		if tok[i] == '_' || (tok[i] >= 'A' && tok[i] <= 'Z') {
			return false
		}
	}
	return true
}

// mentionsFile reports whether text names filePath, either in full or by
// its base name at identifier boundaries ("domain.go" does not mention
// "main.go").
func mentionsFile(text, filePath string) bool {
	if filePath == "" {
		return false
	}
	if strings.Contains(text, filePath) {
		return true
	}
	base := path.Base(filePath)
	if base == "" || base == "." || base == "/" {
		return false
	}
	for off := 0; off+len(base) <= len(text); {
		i := strings.Index(text[off:], base)
		if i < 0 {
			return false
		}
		i += off
		after := i + len(base)
		beforeOK := i == 0 || !isIdentByte(text[i-1])
		afterOK := after >= len(text) || !isIdentByte(text[after])
		if beforeOK && afterOK {
			return true
		}
		off = i + 1
	}
	return false
}

// detectKind classifies an artifact file from its path when the
// manifest entry leaves Kind unset.
func detectKind(rel string) string {
	lower := strings.ToLower(rel)
	base := strings.ToLower(path.Base(rel))
	ext := path.Ext(base)
	switch ext {
	case ".sql", ".prisma":
		return "schema"
	case ".graphql", ".gql", ".proto":
		return "api"
	case ".tf", ".hcl", ".tfvars":
		return "infra"
	case ".md", ".markdown", ".rst", ".txt":
		return "doc"
	}
	if base == "kustomization.yaml" || base == "kustomization.yml" || base == "chart.yaml" {
		return "infra"
	}
	if strings.Contains(lower, "openapi") || strings.Contains(lower, "swagger") {
		return "api"
	}
	if strings.Contains(lower, "/adr") || strings.Contains(lower, "adr/") || strings.Contains(lower, "decision") {
		return "doc"
	}
	if ext == ".yaml" || ext == ".yml" || ext == ".json" {
		return "infra"
	}
	return "doc"
}

// expandGlob resolves a manifest path entry against root and returns
// the matching repo-relative file paths. A literal path, a single-
// segment glob (filepath.Glob), and a ** recursive glob are all
// supported.
func expandGlob(root, pattern string) []string {
	pattern = strings.TrimPrefix(filepath.ToSlash(pattern), "./")
	if pattern == "" {
		return nil
	}
	// A manifest glob resolves against the repo, so a symlink out of the
	// repo must not widen it. os.Stat and filepath.Glob both follow links,
	// which would otherwise let `docs/schema.sql -> /etc/shadow` satisfy an
	// `artifacts:` entry and be served verbatim by get_artifact.
	// Every link along a path is resolved, a linked directory included;
	// the root and each directory are resolved once for the whole expansion.
	confine := pathguard.NewConfiner(root)
	if !strings.ContainsAny(pattern, "*?[") {
		abs := filepath.Join(root, pattern)
		if confine.Escapes(abs) {
			return nil
		}
		if info, err := os.Stat(abs); err == nil && !info.IsDir() {
			return []string{pattern}
		}
		return nil
	}
	if !strings.Contains(pattern, "**") {
		matches, err := filepath.Glob(filepath.Join(root, filepath.FromSlash(pattern)))
		if err != nil {
			return nil
		}
		var out []string
		for _, m := range matches {
			if confine.Escapes(m) {
				continue
			}
			if info, err := os.Stat(m); err == nil && !info.IsDir() {
				if rel, err := filepath.Rel(root, m); err == nil {
					out = append(out, filepath.ToSlash(rel))
				}
			}
		}
		return out
	}
	// Recursive ** — walk the tree and segment-match each file.
	var out []string
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if confine.Escapes(p) {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if matchGlob(pattern, rel) {
			out = append(out, rel)
		}
		return nil
	})
	return out
}

// matchGlob reports whether path matches a glob pattern; "**" matches
// any number of path segments, "*"/"?" match within one segment.
func matchGlob(pattern, p string) bool {
	return matchSegments(strings.Split(pattern, "/"), strings.Split(p, "/"))
}

func matchSegments(pat, seg []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			if len(pat) == 1 {
				return true
			}
			for i := 0; i <= len(seg); i++ {
				if matchSegments(pat[1:], seg[i:]) {
					return true
				}
			}
			return false
		}
		if len(seg) == 0 {
			return false
		}
		if ok, err := path.Match(pat[0], seg[0]); err != nil || !ok {
			return false
		}
		pat, seg = pat[1:], seg[1:]
	}
	return len(seg) == 0
}
