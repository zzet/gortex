package indexer

import (
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/pelletier/go-toml/v2"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/resolver"
)

// solidityRemapIndex resolves non-relative Solidity import specifiers using
// remappings declared in `remappings.txt` and `foundry.toml`. It reads files
// through a manifestTree so committed-tree builds see the snapshot's config
// rather than the working copy.
type solidityRemapIndex struct {
	roots map[string]string
	trees func(root string) manifestTree

	mu    sync.Mutex
	cache map[string][]resolver.SolidityRemapping
}

func newSolidityRemapIndexWithTrees(roots map[string]string, trees func(root string) manifestTree) *solidityRemapIndex {
	usable := make(map[string]string, len(roots))
	for prefix, root := range roots {
		if root != "" {
			usable[prefix] = root
		}
	}
	if len(usable) == 0 {
		return nil
	}
	return &solidityRemapIndex{
		roots: usable,
		trees: trees,
		cache: make(map[string][]resolver.SolidityRemapping),
	}
}

func (x *solidityRemapIndex) tree(root string) manifestTree {
	if x.trees != nil {
		if t := x.trees(root); t != nil {
			return t
		}
	}
	return newDiskManifestTree(root)
}

func (x *solidityRemapIndex) locate(callerFile string) (root, relPath string, ok bool) {
	bestLen := -1
	for prefix, r := range x.roots {
		if prefix == "" {
			continue
		}
		if strings.HasPrefix(callerFile, prefix+"/") && len(prefix) > bestLen {
			bestLen = len(prefix)
			root = r
			relPath = strings.TrimPrefix(callerFile, prefix+"/")
			ok = true
		}
	}
	if ok {
		return root, relPath, true
	}
	if r, exists := x.roots[""]; exists {
		return r, callerFile, true
	}
	return "", "", false
}

func joinSolidityConfigRel(dir, name string) string {
	if dir == "" || dir == "." {
		return name
	}
	return path.Join(dir, name)
}

func parseFoundryTomlRemappings(data []byte) []resolver.SolidityRemapping {
	if len(data) == 0 {
		return nil
	}
	var cfg struct {
		Remappings []string `toml:"remappings"`
		Default    struct {
			Remappings []string `toml:"remappings"`
		} `toml:"default"`
		Profile map[string]struct {
			Remappings []string `toml:"remappings"`
		} `toml:"profile"`
	}
	if err := toml.Unmarshal(data, &cfg); err != nil {
		return nil
	}
	var raw []string
	if def, ok := cfg.Profile["default"]; ok {
		raw = append(raw, def.Remappings...)
	}
	raw = append(raw, cfg.Default.Remappings...)
	raw = append(raw, cfg.Remappings...)
	if len(raw) == 0 && len(cfg.Profile) > 0 {
		names := make([]string, 0, len(cfg.Profile))
		for name := range cfg.Profile {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			raw = append(raw, cfg.Profile[name].Remappings...)
		}
	}
	if len(raw) == 0 {
		return nil
	}
	rules := make([]resolver.SolidityRemapping, 0, len(raw))
	for _, entry := range raw {
		if r, ok := resolver.ParseSolidityRemapping(entry); ok {
			rules = append(rules, r)
		}
	}
	return rules
}

func (x *solidityRemapIndex) rulesForDir(root, dir string) []resolver.SolidityRemapping {
	key := root + "\x00" + dir
	x.mu.Lock()
	if rules, cached := x.cache[key]; cached {
		x.mu.Unlock()
		return rules
	}
	x.mu.Unlock()

	tree := x.tree(root)
	var rules []resolver.SolidityRemapping
	if data, ok := tree.readFile(joinSolidityConfigRel(dir, "remappings.txt")); ok {
		rules = append(rules, resolver.ParseSolidityRemappingsTxt(data)...)
	}
	if data, ok := tree.readFile(joinSolidityConfigRel(dir, "foundry.toml")); ok {
		rules = append(rules, parseFoundryTomlRemappings(data)...)
	}

	x.mu.Lock()
	x.cache[key] = rules
	x.mu.Unlock()
	return rules
}

// Resolve applies Solidity remappings from the nearest ancestor directory
// containing `remappings.txt` or `foundry.toml` up to the repository root.
// Returns the remapped repo-relative path, or "" when no rule matches.
func (x *solidityRemapIndex) Resolve(callerFile, specifier string) string {
	if x == nil || callerFile == "" || specifier == "" {
		return ""
	}
	root, relPath, ok := x.locate(callerFile)
	if !ok {
		return ""
	}
	relPath = strings.ReplaceAll(relPath, "\\", "/")
	dir := path.Dir(relPath)
	for {
		if rules := x.rulesForDir(root, dir); len(rules) > 0 {
			callerRel := relPath
			if dir != "" && dir != "." {
				callerRel = strings.TrimPrefix(relPath, dir+"/")
			}
			if remapped := resolver.ApplySolidityRemappings(rules, callerRel, specifier); remapped != "" {
				if dir == "" || dir == "." {
					return remapped
				}
				return path.Join(dir, remapped)
			}
		}
		if dir == "" || dir == "." || dir == "/" {
			break
		}
		parent := path.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return ""
}

// solidityRemapConfig reports a file that declares Solidity remappings.
func solidityRemapConfig(file string) bool {
	base := path.Base(filepath.ToSlash(file))
	return base == "remappings.txt" || base == "foundry.toml"
}

// solidityConfigDirs returns the directories (repository-relative, "." for the root) below which
// the remappings can have changed when a pass is asked for paths: those of the configs among them
// and the directories. A pass over a directory gets no word of a changed config in it that has no
// extractor.
func (idx *Indexer) solidityConfigDirs(paths []string) []string {
	var dirs []string
	for _, p := range paths {
		rel := path.Clean(idx.relKey(p))
		if solidityRemapConfig(p) {
			dirs = append(dirs, path.Dir(rel))
		} else if info, err := os.Stat(p); err == nil && info.IsDir() {
			dirs = append(dirs, rel)
		}
	}
	return dirs
}

// retargetedSolidityFiles returns the absolute paths of the Solidity files with an import that
// leads to another file than the stored one, and of all files that import them, directly or
// through others: the calls of those can have another target too. It looks at the saved files and
// at all below solidityConfigDirs. The stored graph has to be the one before the batch.
func (idx *Indexer) retargetedSolidityFiles(changed []string) (retargeted, importers []string) {
	var check []string
	for _, file := range changed {
		if strings.HasSuffix(file, ".sol") {
			check = append(check, idx.prefixPath(idx.relKey(file)))
		}
	}
	if len(idx.solidityDirs) > 0 {
		for _, file := range graph.ReadRepoFilePaths(idx.graph, idx.repoPrefix, "", nil, []string{".sol"}) {
			rel := strings.TrimPrefix(file, idx.prefixPath(""))
			if slices.ContainsFunc(idx.solidityDirs, func(dir string) bool { return dir == "." || strings.HasPrefix(rel, dir+"/") }) {
				check = append(check, file)
			}
		}
	}
	if len(check) == 0 {
		return nil, nil
	}
	idx.resetSolidityRemapCache()
	moved := idx.movedSolidityImports(appendUniqueSorted(nil, check...))
	for _, file := range moved {
		abs := filepath.Clean(filepath.Join(idx.rootPath, filepath.FromSlash(strings.TrimPrefix(file, idx.prefixPath("")))))
		if idx.importerOnDisk(abs) {
			retargeted = append(retargeted, abs)
		}
	}
	for _, abs := range slices.Sorted(maps.Keys(idx.solidityImporters(moved))) {
		if idx.importerOnDisk(abs) {
			importers = append(importers, abs)
		}
	}
	return retargeted, importers
}

// movedSolidityImports returns those of the Solidity files (graph paths) with an import that leads
// to another file of the graph now than its stored link does. A file that is not in the graph is not
// among them. The imports are compared one by one in their order, so two that change places count,
// and lines added above them do not. "" is an import that leads to no file of the repository.
func (idx *Indexer) movedSolidityImports(files []string) []string {
	targets := map[string][]string{}
	ids := slices.Clone(files)
	tree := idx.manifestTree()
	for _, file := range files {
		src, ok := tree.readFile(strings.TrimPrefix(file, idx.prefixPath("")))
		if !ok {
			continue
		}
		targets[file] = nil
		for _, specifier := range languages.SolidityImports(src) {
			target := resolver.SolidityImportPath(idx.resolveSolidityRemapping, file, idx.repoPrefix, specifier)
			targets[file] = append(targets[file], target)
			if target != "" {
				ids = append(ids, target)
			}
		}
	}
	nodes := idx.graph.GetNodesByIDs(appendUniqueSorted(nil, ids...))
	edges := idx.graph.GetOutEdgesByNodeIDs(files)
	var moved []string
	for _, file := range files {
		current, read := targets[file]
		if !read || nodes[file] == nil || nodes[file].Meta["skip_reason"] != nil {
			continue // a file over the size limit has no links
		}
		for i, target := range current {
			if n := nodes[target]; n == nil || n.Kind != graph.KindFile {
				current[i] = ""
			}
		}
		imports := slices.DeleteFunc(slices.Clone(edges[file]), func(e *graph.Edge) bool { return e == nil || e.Kind != graph.EdgeImports })
		slices.SortFunc(imports, func(a, b *graph.Edge) int { return a.Line - b.Line })
		var stored []string
		for _, e := range imports {
			target := e.To
			if !strings.HasSuffix(target, ".sol") || graph.IsUnresolvedTarget(target) || strings.HasPrefix(target, "external::") {
				target = ""
			}
			stored = append(stored, target)
		}
		if !slices.Equal(stored, current) {
			moved = append(moved, file)
		}
	}
	return moved
}
