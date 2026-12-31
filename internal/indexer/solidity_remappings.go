package indexer

import (
	"path"
	"sort"
	"strings"
	"sync"

	"github.com/pelletier/go-toml/v2"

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
