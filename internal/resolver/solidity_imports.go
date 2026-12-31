package resolver

import (
	"bufio"
	"bytes"
	"path"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// SolidityRemappingResolver rewrites a non-relative Solidity import specifier
// using remappings declared in `remappings.txt` and `foundry.toml`. callerFile
// is the importing file's graph path (repo-prefixed in multi-repo mode);
// specifier is the verbatim import specifier. It returns the remapped
// repo-relative `.sol` path (slash-separated) when a remapping matches, or ""
// when no remapping applies.
type SolidityRemappingResolver func(callerFile, specifier string) string

// SetSolidityRemappingResolver installs a Solidity remapping expander. Pass nil
// to detach.
func (r *Resolver) SetSolidityRemappingResolver(fn SolidityRemappingResolver) {
	r.solidityRemap = fn
}

// SetSolidityRemappingResolver installs a Solidity remapping expander on the
// cross-repo resolver. Same contract as the Resolver method.
func (cr *CrossRepoResolver) SetSolidityRemappingResolver(fn SolidityRemappingResolver) {
	cr.solidityRemap = fn
}

// SolidityRemapping represents one `[context:]prefix=target` Solidity/Foundry
// import remapping entry.
type SolidityRemapping struct {
	Context string
	Prefix  string
	Target  string
}

func normalizeSolidityRemapPath(s string) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "\\", "/")
	for strings.HasPrefix(s, "./") {
		s = strings.TrimPrefix(s, "./")
	}
	return s
}

// ParseSolidityRemapping parses one `[context:]prefix=target` remapping entry.
// Blank lines, `#`/`//` comments, and entries without a non-empty prefix and
// `=` return ok=false.
func ParseSolidityRemapping(raw string) (SolidityRemapping, bool) {
	line := strings.TrimSpace(raw)
	if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") {
		return SolidityRemapping{}, false
	}
	lhs, rhs, ok := strings.Cut(line, "=")
	if !ok {
		return SolidityRemapping{}, false
	}
	var ctx, prefix string
	if c, p, hasCtx := strings.Cut(lhs, ":"); hasCtx {
		ctx = normalizeSolidityRemapPath(c)
		prefix = normalizeSolidityRemapPath(p)
	} else {
		prefix = normalizeSolidityRemapPath(lhs)
	}
	if prefix == "" {
		return SolidityRemapping{}, false
	}
	target := normalizeSolidityRemapPath(rhs)
	if strings.HasSuffix(prefix, "/") && target != "" && !strings.HasSuffix(target, "/") {
		target += "/"
	}
	return SolidityRemapping{
		Context: ctx,
		Prefix:  prefix,
		Target:  target,
	}, true
}

// ParseSolidityRemappingsTxt parses `remappings.txt` content into remapping
// rules in file order.
func ParseSolidityRemappingsTxt(data []byte) []SolidityRemapping {
	if len(data) == 0 {
		return nil
	}
	var rules []SolidityRemapping
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		if r, ok := ParseSolidityRemapping(sc.Text()); ok {
			rules = append(rules, r)
		}
	}
	return rules
}

func solidityRemapContextMatches(callerRel, ctx string) bool {
	if ctx == "" {
		return true
	}
	if strings.HasSuffix(ctx, "/") {
		return strings.HasPrefix(callerRel, ctx)
	}
	return callerRel == ctx || strings.HasPrefix(callerRel, ctx+"/")
}

// ApplySolidityRemappings applies the longest-matching-prefix remapping rule
// from rules to specifier for a file at callerRel (relative to the config
// directory). Ties on prefix length prefer the longest matching context, then
// the earlier rule in rules. Returns "" when specifier is relative or no rule
// matches.
func ApplySolidityRemappings(rules []SolidityRemapping, callerRel, specifier string) string {
	if len(rules) == 0 {
		return ""
	}
	spec := strings.ReplaceAll(strings.TrimSpace(specifier), "\\", "/")
	if spec == "" || strings.HasPrefix(spec, "./") || strings.HasPrefix(spec, "../") || path.IsAbs(spec) || (len(spec) > 1 && spec[1] == ':') {
		return ""
	}
	caller := normalizeSolidityRemapPath(callerRel)
	var best SolidityRemapping
	matched := false
	for _, rule := range rules {
		if rule.Prefix == "" || !strings.HasPrefix(spec, rule.Prefix) {
			continue
		}
		if !solidityRemapContextMatches(caller, rule.Context) {
			continue
		}
		if !matched ||
			len(rule.Prefix) > len(best.Prefix) ||
			(len(rule.Prefix) == len(best.Prefix) && len(rule.Context) > len(best.Context)) {
			best = rule
			matched = true
		}
	}
	if !matched {
		return ""
	}
	rest := strings.TrimPrefix(spec, best.Prefix)
	return path.Clean(best.Target + rest)
}

func isSolidityImport(e *graph.Edge) bool {
	return e != nil && strings.HasSuffix(e.FilePath, ".sol")
}

// SolidityImportPath returns the graph path of the file that the import
// specifier spec means in the Solidity file from: a relative (`./`, `../`),
// remapped, or repository-root `.sol` path. It returns "" for a specifier that
// leads out of the repository. Whether the file exists is up to the caller.
func SolidityImportPath(remap SolidityRemappingResolver, from, repo, spec string) string {
	spec = strings.ReplaceAll(strings.TrimSpace(spec), "\\", "/")
	if spec == "" || path.IsAbs(spec) || (len(spec) > 1 && spec[1] == ':') {
		return ""
	}
	prefix := ""
	if repo != "" {
		prefix = repo + "/"
	}
	var candidate string
	if strings.HasPrefix(spec, "./") || strings.HasPrefix(spec, "../") {
		file := strings.TrimPrefix(from, prefix)
		candidate = path.Join(path.Dir(file), spec)
	} else {
		if remap != nil {
			if remapped := remap(from, spec); remapped != "" {
				spec = strings.ReplaceAll(strings.TrimSpace(remapped), "\\", "/")
			}
		}
		if !strings.HasSuffix(spec, ".sol") {
			return ""
		}
		candidate = path.Clean(spec)
	}
	if candidate == "." || candidate == ".." || strings.HasPrefix(candidate, "../") {
		return ""
	}
	return prefix + candidate
}

func resolveSolidityImportWith(
	getNode func(string) *graph.Node,
	remap SolidityRemappingResolver,
	from, repo, spec string,
) string {
	target := SolidityImportPath(remap, from, repo, spec)
	if target == "" {
		return ""
	}
	if n := getNode(target); n != nil && n.Kind == graph.KindFile {
		return n.ID
	}
	return ""
}

// resolveSolidityImport resolves a Solidity relative (`./`, `../`), remapped,
// or repository-root `.sol` import path to its in-repo file node ID.
func (r *Resolver) resolveSolidityImport(from, repo, spec string) string {
	return resolveSolidityImportWith(r.requireGetNode, r.solidityRemap, from, repo, spec)
}

func (cr *CrossRepoResolver) resolveSolidityImport(from, repo, spec string) string {
	return resolveSolidityImportWith(cr.cachedGetNode, cr.solidityRemap, from, repo, spec)
}

// solidityFileHasUnresolvedImport reports whether filePath (a `.sol` file) has
// at least one EdgeImports edge whose target could not be resolved to an
// in-repo file. Cached per file for the duration of the cross-repo pass.
func (cr *CrossRepoResolver) solidityFileHasUnresolvedImport(filePath string) bool {
	if !strings.HasSuffix(filePath, ".sol") {
		return false
	}
	if v, ok := cr.solUnresolvedImport.Load(filePath); ok {
		return v.(bool)
	}
	repo := ""
	if n := cr.cachedGetNode(filePath); n != nil {
		repo = n.RepoPrefix
	}
	hasUnresolved := false
	for _, imp := range cr.graph.GetOutEdges(filePath) {
		if imp == nil || imp.Kind != graph.EdgeImports {
			continue
		}
		if !importClosureSkipsTarget(imp.To) {
			continue
		}
		if raw := graph.UnresolvedName(imp.To); strings.HasPrefix(raw, "import::") {
			if cr.resolveSolidityImport(filePath, repo, strings.TrimPrefix(raw, "import::")) != "" {
				continue
			}
		} else if ext, ok := strings.CutPrefix(imp.To, "external::"); ok {
			if cr.resolveSolidityImport(filePath, repo, ext) != "" {
				continue
			}
		}
		hasUnresolved = true
		break
	}
	cr.solUnresolvedImport.Store(filePath, hasUnresolved)
	return hasUnresolved
}

// resolveSolidityExternalImport resolves a stored `external::<path>` import
// edge target from a `.sol` file to its in-repo file node ID when that file
// now exists in the graph (e.g. upgraded stores or files added after an
// importer was first indexed).
func (r *Resolver) resolveSolidityExternalImport(from, to string) string {
	if !strings.HasSuffix(from, ".sol") {
		return ""
	}
	ext, ok := strings.CutPrefix(to, "external::")
	if !ok {
		return ""
	}
	repo := ""
	if n := r.requireGetNode(from); n != nil {
		repo = n.RepoPrefix
	}
	return r.resolveSolidityImport(from, repo, ext)
}

func (r *Resolver) resolveSolidityImportTarget(fromFile, repo, target string) string {
	if target == "" {
		return ""
	}
	if strings.HasSuffix(fromFile, ".sol") {
		if raw := graph.UnresolvedName(target); strings.HasPrefix(raw, "import::") {
			target = r.resolveSolidityImport(fromFile, repo, strings.TrimPrefix(raw, "import::"))
		} else if ext, ok := strings.CutPrefix(target, "external::"); ok {
			target = r.resolveSolidityImport(fromFile, repo, ext)
		}
	}
	if target == "" || importClosureSkipsTarget(target) {
		return ""
	}
	return target
}

// solidityImportHops computes and caches the shortest import hop distance from
// callerFile to every transitively imported file once per caller `.sol` file
// per resolver pass.
func (r *Resolver) solidityImportHops(callerFile, repo string) map[string]int {
	imports := r.callerEvidence(callerFile)
	imports.solHopsOnce.Do(func() {
		visited := map[string]struct{}{callerFile: {}}
		frontier := []string{callerFile}
		var hops map[string]int
		for depth := 1; len(frontier) > 0; depth++ {
			var next []string
			for _, cur := range frontier {
				for _, imp := range r.callerOutEdges(cur) {
					if imp == nil || imp.Kind != graph.EdgeImports {
						continue
					}
					target := r.resolveSolidityImportTarget(cur, repo, imp.To)
					if target == "" {
						continue
					}
					if _, seen := visited[target]; seen {
						continue
					}
					visited[target] = struct{}{}
					if hops == nil {
						hops = make(map[string]int)
					}
					hops[target] = depth
					if strings.HasSuffix(target, ".sol") {
						next = append(next, target)
					}
				}
			}
			frontier = next
		}
		imports.solHops = hops
	})
	return imports.solHops
}

// solidityImportedCallee resolves a bare Solidity call or modifier use to a
// callable declared in a file imported directly or transitively by e.FilePath.
// The nearest import hop wins. If several declarations are equally near, it
// returns none of them and open is true: the call means one of them, so a
// declaration that the file imports from farther away, or not at all, is wrong.
func (r *Resolver) solidityImportedCallee(e *graph.Edge, candidates []*graph.Node) (pick *graph.Node, open bool) {
	if e == nil || !strings.HasSuffix(e.FilePath, ".sol") || len(candidates) == 0 {
		return nil, false
	}
	hops := r.solidityImportHops(e.FilePath, r.callerRepoPrefix(e))
	if len(hops) == 0 {
		return nil, false
	}
	bestHop := 0
	for _, c := range candidates {
		if (c.Kind != graph.KindFunction && c.Kind != graph.KindMethod) || c.FilePath == "" {
			continue
		}
		d, ok := hops[c.FilePath]
		if !ok {
			continue
		}
		if pick == nil || d < bestHop {
			pick, bestHop, open = c, d, false
		} else if d == bestHop && c.ID != pick.ID {
			open = true
		}
	}
	if open {
		return nil, true
	}
	return pick, false
}

// solidityNamedCallee resolves `Owner.method(...)`, where the call names the
// library or contract itself. Of the files that the caller's file imports, and
// that file, the nearest one that declares both names wins. It returns nil if
// none does, or if two are equally near.
func (r *Resolver) solidityNamedCallee(e *graph.Edge, candidates []*graph.Node) *graph.Node {
	if e == nil || !strings.HasSuffix(e.FilePath, ".sol") {
		return nil
	}
	owner := scopeMetaString(e.Meta, "receiver_name")
	if owner == "" {
		return nil
	}
	var pick *graph.Node
	bestHop, tied := 0, false
	for _, c := range candidates {
		if (c.Kind != graph.KindFunction && c.Kind != graph.KindMethod) || c.FilePath == "" {
			continue
		}
		hop := 0
		if c.FilePath != e.FilePath {
			imported := false
			if hop, imported = r.solidityImportHops(e.FilePath, r.callerRepoPrefix(e))[c.FilePath]; !imported {
				continue
			}
		}
		declared := r.cachedGetNode(c.FilePath + "::" + owner)
		if declared == nil || declared.Kind != graph.KindType && declared.Kind != graph.KindInterface {
			continue
		}
		switch {
		case pick == nil || hop < bestHop:
			pick, bestHop, tied = c, hop, false
		case hop == bestHop && c.ID != pick.ID:
			tied = true
		}
	}
	if tied {
		return nil
	}
	return pick
}

// bindSolidityCallee links e to the callee that the imports of its file lead to.
// Solidity calls are bare names here, also member calls (`token.transfer(...)`)
// and `emit` expressions, so the link is ast_inferred and not ast_resolved.
func bindSolidityCallee(e *graph.Edge, callee *graph.Node, stats *ResolveStats) {
	e.To, e.Origin, e.Confidence = callee.ID, graph.OriginASTInferred, 0.7
	if e.Meta == nil {
		e.Meta = make(map[string]any)
	}
	e.Meta["resolution"] = resolutionImportClosure
	stats.Resolved++
}
