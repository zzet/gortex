package config

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"time"

	"github.com/gofrs/flock"
	"gopkg.in/yaml.v3"

	"github.com/zzet/gortex/internal/pathkey"
)

const globalConfigLockRetry = 15 * time.Millisecond

// globalConfigLockTimeout bounds the wait for another process's save, so a
// stuck holder fails this save instead of hanging it; a variable for tests.
var globalConfigLockTimeout = 10 * time.Second

// lockGlobalConfigFile acquires a cross-process advisory file lock next to the
// global config file (config.yaml.lock) using flock on Unix and LockFileEx on
// Windows. The sidecar lock file is intentionally left on disk on unlock so
// contending processes never lock distinct inodes.
func lockGlobalConfigFile(path string) (func(), error) {
	lockPath := filepath.Clean(path) + ".lock"
	lock := flock.New(lockPath)
	ctx, cancel := context.WithTimeout(context.Background(), globalConfigLockTimeout)
	defer cancel()
	locked, err := lock.TryLockContext(ctx, globalConfigLockRetry)
	if err != nil {
		_ = lock.Close()
		return nil, fmt.Errorf("locking global config %s: %w", lockPath, err)
	}
	if !locked {
		_ = lock.Close()
		return nil, fmt.Errorf("locking global config %s: timed out", lockPath)
	}
	return func() { _ = lock.Unlock() }, nil
}

// readRegularConfigFileIfPresent reads path when it exists as a regular file.
// Missing files and non-regular paths (such as a directory blocking atomic
// replacement) return hasFile=false so the atomic writer surfaces its own error.
func readRegularConfigFileIfPresent(path string) ([]byte, bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if !info.Mode().IsRegular() {
		return nil, false, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return data, true, nil
}

func marshalGlobalConfigToMap(gc *GlobalConfig) ([]byte, map[string]any, error) {
	data, err := yaml.Marshal(gc)
	if err != nil {
		return nil, nil, fmt.Errorf("marshaling global config: %w", err)
	}
	m, err := unmarshalYAMLMap(data)
	if err != nil {
		return nil, nil, fmt.Errorf("decoding marshaled global config: %w", err)
	}
	return data, m, nil
}

func unmarshalYAMLMap(data []byte) (map[string]any, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return map[string]any{}, nil
	}
	var m map[string]any
	if err := yaml.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	if m == nil {
		return map[string]any{}, nil
	}
	return m, nil
}

func sameConfigPath(a, b string) bool {
	if a == b {
		return true
	}
	return pathkey.SamePathIdentity(normalizePath(a), normalizePath(b))
}

// buildTrustAfterFileDeleted returns the build trust to write when config.yaml
// is missing at save time. The deletion counts as removing the lsp.build_trust
// entries this instance loaded (base), so it is a 3-way merge with an empty
// file: entries unchanged since the load are dropped, entries added or changed
// since are kept.
func buildTrustAfterFileDeleted(base map[string]any, current LSPBuildTrust) (LSPBuildTrust, error) {
	if len(current.Global) == 0 && len(current.Projects) == 0 {
		return current, nil
	}
	baseTrust := map[string]any{}
	if lsp, ok := base["lsp"].(map[string]any); ok {
		if bt, ok := lsp["build_trust"].(map[string]any); ok {
			baseTrust = bt
		}
	}
	data, err := yaml.Marshal(current)
	if err != nil {
		return LSPBuildTrust{}, fmt.Errorf("marshaling lsp build trust: %w", err)
	}
	ours, err := unmarshalYAMLMap(data)
	if err != nil {
		return LSPBuildTrust{}, fmt.Errorf("decoding lsp build trust: %w", err)
	}
	merged := mergeYAMLMaps([]string{"lsp", "build_trust"}, baseTrust, map[string]any{}, ours)
	data, err = yaml.Marshal(merged)
	if err != nil {
		return LSPBuildTrust{}, fmt.Errorf("marshaling lsp build trust: %w", err)
	}
	var out LSPBuildTrust
	if err := yaml.Unmarshal(data, &out); err != nil {
		return LSPBuildTrust{}, fmt.Errorf("decoding lsp build trust: %w", err)
	}
	return out, nil
}

// newGlobalConfigID returns a fresh config_id for a newly created file.
func newGlobalConfigID() (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generating config id: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// yamlString returns m[key] when it is a string, else "".
func yamlString(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

// recreatedFileMergeBase is the merge base for a save into a file deleted and
// recreated since this instance loaded: only the loaded lsp.build_trust, so
// the deletion still removes it, while every other setting this instance holds
// counts as added and is kept next to what the new file has.
func recreatedFileMergeBase(loaded map[string]any) map[string]any {
	base := map[string]any{}
	if lsp, ok := loaded["lsp"].(map[string]any); ok {
		if bt, ok := lsp["build_trust"]; ok {
			base["lsp"] = map[string]any{"build_trust": bt}
		}
	}
	return base
}

func (gc *GlobalConfig) applyMergedFieldsLocked(merged *GlobalConfig) {
	gc.Edit = merged.Edit
	gc.Projects = merged.Projects
	gc.Repos = merged.Repos
	gc.ActiveProject = merged.ActiveProject
	gc.Exclude = merged.Exclude
	gc.LLM = merged.LLM
	gc.Embedding = merged.Embedding
	gc.MisplacedSemantic = merged.MisplacedSemantic
	gc.Daemon = merged.Daemon
	gc.MCP = merged.MCP
	gc.Review = merged.Review
	gc.Agents = merged.Agents
	gc.LSP = merged.LSP
	gc.ConfigID = merged.ConfigID
}

// mergeGlobalConfigMaps performs a recursive 3-way merge of base (what this
// GlobalConfig observed at LoadGlobal or its last Save), disk (what another
// process has written to config.yaml since), and ours (this GlobalConfig's
// current state).
//
// Keys untouched by ours always keep disk's value (including unknown top-level
// keys and keys added or edited by another process such as lsp.build_trust).
// Keys untouched by disk take ours (including explicit deletions). When both
// sides change the same container, nested maps merge recursively and structured
// lists (repos, projects.<name>.repos, lsp.build_trust.projects, exclude, etc.)
// perform element-wise 3-way merges; leaf scalar conflicts take ours.
func mergeGlobalConfigMaps(base, disk, ours map[string]any) map[string]any {
	return mergeYAMLMaps(nil, base, disk, ours)
}

func mergeYAMLMaps(keyPath []string, base, disk, ours map[string]any) map[string]any {
	keySet := make(map[string]struct{}, len(base)+len(disk)+len(ours))
	for k := range base {
		keySet[k] = struct{}{}
	}
	for k := range disk {
		keySet[k] = struct{}{}
	}
	for k := range ours {
		keySet[k] = struct{}{}
	}
	keys := make([]string, 0, len(keySet))
	for k := range keySet {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	result := make(map[string]any, len(keys))
	for _, k := range keys {
		bVal, inBase := base[k]
		dVal, inDisk := disk[k]
		oVal, inOurs := ours[k]

		oursChanged := (inOurs != inBase) || (inOurs && !reflect.DeepEqual(oVal, bVal))
		diskChanged := (inDisk != inBase) || (inDisk && !reflect.DeepEqual(dVal, bVal))

		if !oursChanged {
			if inDisk {
				result[k] = cloneYAMLValue(dVal)
			}
			continue
		}
		if !diskChanged {
			if inOurs {
				result[k] = cloneYAMLValue(oVal)
			}
			continue
		}

		// Both sides changed k relative to base.
		childPath := append(slices.Clip(keyPath), k)

		if bMap, dMap, oMap, ok := asYAMLMapTriple(bVal, inBase, dVal, inDisk, oVal, inOurs); ok {
			merged := mergeYAMLMaps(childPath, bMap, dMap, oMap)
			if len(merged) > 0 || (inOurs && oVal != nil && len(oMap) == 0) {
				result[k] = merged
			}
			continue
		}

		if bSlice, dSlice, oSlice, ok := asYAMLSliceTriple(bVal, inBase, dVal, inDisk, oVal, inOurs); ok {
			if merged, handled := mergeYAMLList(childPath, bSlice, dSlice, oSlice); handled {
				if len(merged) > 0 || (inOurs && oVal != nil) {
					result[k] = merged
				}
				continue
			}
		}

		// Leaf scalar conflict or unstructured list: current writer wins.
		if inOurs {
			result[k] = cloneYAMLValue(oVal)
		}
	}
	return result
}

func asYAMLMapTriple(bVal any, inBase bool, dVal any, inDisk bool, oVal any, inOurs bool) (bMap, dMap, oMap map[string]any, ok bool) {
	bMap, bHas, bOK := asYAMLMapOrAbsent(bVal, inBase)
	dMap, dHas, dOK := asYAMLMapOrAbsent(dVal, inDisk)
	oMap, oHas, oOK := asYAMLMapOrAbsent(oVal, inOurs)
	if !bOK || !dOK || !oOK || (!bHas && !dHas && !oHas) {
		return nil, nil, nil, false
	}
	return bMap, dMap, oMap, true
}

func asYAMLMapOrAbsent(val any, present bool) (m map[string]any, isMap bool, ok bool) {
	if !present || val == nil {
		return map[string]any{}, false, true
	}
	if m, ok := val.(map[string]any); ok {
		return m, true, true
	}
	return nil, false, false
}

func asYAMLSliceTriple(bVal any, inBase bool, dVal any, inDisk bool, oVal any, inOurs bool) (bSlice, dSlice, oSlice []any, ok bool) {
	bSlice, bHas, bOK := asYAMLSliceOrAbsent(bVal, inBase)
	dSlice, dHas, dOK := asYAMLSliceOrAbsent(dVal, inDisk)
	oSlice, oHas, oOK := asYAMLSliceOrAbsent(oVal, inOurs)
	if !bOK || !dOK || !oOK || (!bHas && !dHas && !oHas) {
		return nil, nil, nil, false
	}
	return bSlice, dSlice, oSlice, true
}

func asYAMLSliceOrAbsent(val any, present bool) (s []any, isSlice bool, ok bool) {
	if !present || val == nil {
		return nil, false, true
	}
	if s, ok := val.([]any); ok {
		return s, true, true
	}
	return nil, false, false
}

func mergeYAMLList(keyPath []string, base, disk, ours []any) ([]any, bool) {
	switch {
	case isRepoListPath(keyPath):
		return mergeKeyedMapSlice(keyPath, base, disk, ours, stringFieldKey("path"), true)
	case isLSPTrustProjectsPath(keyPath):
		return mergeKeyedMapSlice(keyPath, base, disk, ours, lspTrustProjectKey, false)
	case len(keyPath) > 0 && keyPath[len(keyPath)-1] == "file_grants":
		return mergeKeyedMapSlice(keyPath, base, disk, ours, stringFieldKey("path"), false)
	case len(keyPath) > 0 && keyPath[len(keyPath)-1] == "cross_workspace_deps":
		return mergeKeyedMapSlice(keyPath, base, disk, ours, stringFieldKey("workspace"), false)
	case isStringListPath(keyPath):
		return mergeStringSlice(base, disk, ours)
	default:
		return nil, false
	}
}

func isRepoListPath(p []string) bool {
	if len(p) == 1 && p[0] == "repos" {
		return true
	}
	return len(p) == 3 && p[0] == "projects" && p[2] == "repos"
}

func isLSPTrustProjectsPath(p []string) bool {
	return len(p) == 3 && p[0] == "lsp" && p[1] == "build_trust" && p[2] == "projects"
}

func isStringListPath(p []string) bool {
	if len(p) == 0 {
		return false
	}
	last := p[len(p)-1]
	// lsp.build_trust.projects[].servers is left out on purpose: an empty list
	// there trusts every server, so a set merge of two narrowed lists could
	// widen trust. Both sides changing it falls back to this writer's list.
	if last == "exclude" || last == "modules" {
		return true
	}
	if len(p) == 3 && p[0] == "lsp" && p[1] == "build_trust" && p[2] == "global" {
		return true
	}
	if len(p) == 3 && p[0] == "mcp" && p[1] == "tools" && (p[2] == "allow" || p[2] == "deny") {
		return true
	}
	return false
}

func stringFieldKey(field string) func(map[string]any) (string, bool) {
	return func(m map[string]any) (string, bool) {
		v, ok := m[field].(string)
		if !ok || v == "" {
			return "", false
		}
		return v, true
	}
}

func lspTrustProjectKey(m map[string]any) (string, bool) {
	v, ok := m["root"].(string)
	if !ok || v == "" {
		return "", false
	}
	return cleanTrustRoot(v), true
}

type keyedYAMLItem struct {
	key string
	val map[string]any
}

func indexKeyedMapSlice(slice []any, keyFn func(map[string]any) (string, bool)) ([]keyedYAMLItem, map[string]map[string]any, bool) {
	items := make([]keyedYAMLItem, 0, len(slice))
	byKey := make(map[string]map[string]any, len(slice))
	for _, raw := range slice {
		m, ok := raw.(map[string]any)
		if !ok {
			return nil, nil, false
		}
		k, ok := keyFn(m)
		if !ok {
			return nil, nil, false
		}
		if _, dup := byKey[k]; dup {
			return nil, nil, false
		}
		items = append(items, keyedYAMLItem{key: k, val: m})
		byKey[k] = m
	}
	return items, byKey, true
}

func mergeKeyedMapSlice(
	keyPath []string,
	base, disk, ours []any,
	keyFn func(map[string]any) (string, bool),
	dedupeRepoIdentity bool,
) ([]any, bool) {
	_, baseByKey, ok := indexKeyedMapSlice(base, keyFn)
	if !ok {
		return nil, false
	}
	diskItems, diskByKey, ok := indexKeyedMapSlice(disk, keyFn)
	if !ok {
		return nil, false
	}
	oursItems, oursByKey, ok := indexKeyedMapSlice(ours, keyFn)
	if !ok {
		return nil, false
	}

	entryPath := append(slices.Clip(keyPath), "*")
	merged := make([]any, 0, len(diskItems)+len(oursItems))
	emitted := make(map[string]bool, len(diskItems)+len(oursItems))
	// Track positions of entries newly added by disk (not in base) so a
	// concurrent case-variant addition of the same repo directory in ours
	// coalesces instead of duplicating.
	type addedDiskEntry struct {
		index int
		path  string
	}
	var diskOnlyAdded []addedDiskEntry

	for _, item := range diskItems {
		bItem, inBase := baseByKey[item.key]
		oItem, inOurs := oursByKey[item.key]
		switch {
		case inOurs && inBase:
			merged = append(merged, mergeYAMLMaps(entryPath, bItem, item.val, oItem))
			emitted[item.key] = true
		case inOurs && !inBase:
			merged = append(merged, mergeYAMLMaps(entryPath, map[string]any{}, item.val, oItem))
			emitted[item.key] = true
		case !inOurs && inBase:
			// Present in base and explicitly removed by ours: drop it.
		case !inOurs && !inBase:
			// Newly added on disk by another process: preserve it.
			idx := len(merged)
			merged = append(merged, cloneYAMLValue(item.val))
			emitted[item.key] = true
			if dedupeRepoIdentity {
				diskOnlyAdded = append(diskOnlyAdded, addedDiskEntry{index: idx, path: normalizePath(item.key)})
			}
		}
	}

	for _, item := range oursItems {
		if emitted[item.key] {
			continue
		}
		if bItem, inBase := baseByKey[item.key]; inBase {
			// Present in base and removed on disk by another process. Keep it
			// only if ours actively modified this entry; otherwise honour the
			// concurrent deletion.
			if !reflect.DeepEqual(item.val, bItem) {
				merged = append(merged, cloneYAMLValue(item.val))
				emitted[item.key] = true
			}
			continue
		}
		if _, inDisk := diskByKey[item.key]; inDisk {
			continue
		}
		if dedupeRepoIdentity {
			oursNorm := normalizePath(item.key)
			coalesced := false
			for _, added := range diskOnlyAdded {
				if pathkey.SamePathIdentity(added.path, oursNorm) {
					if dMap, ok := merged[added.index].(map[string]any); ok {
						combined := mergeYAMLMaps(entryPath, map[string]any{}, dMap, item.val)
						// Preserve disk's path spelling as the identity anchor.
						if p, hasPath := dMap["path"]; hasPath {
							combined["path"] = p
						}
						merged[added.index] = combined
					}
					coalesced = true
					break
				}
			}
			if coalesced {
				emitted[item.key] = true
				continue
			}
		}
		merged = append(merged, cloneYAMLValue(item.val))
		emitted[item.key] = true
	}

	return merged, true
}

func mergeStringSlice(base, disk, ours []any) ([]any, bool) {
	toStrings := func(in []any) ([]string, map[string]bool, bool) {
		list := make([]string, 0, len(in))
		set := make(map[string]bool, len(in))
		for _, raw := range in {
			s, ok := raw.(string)
			if !ok {
				return nil, nil, false
			}
			list = append(list, s)
			set[s] = true
		}
		return list, set, true
	}

	_, baseSet, ok := toStrings(base)
	if !ok {
		return nil, false
	}
	diskList, diskSet, ok := toStrings(disk)
	if !ok {
		return nil, false
	}
	oursList, oursSet, ok := toStrings(ours)
	if !ok {
		return nil, false
	}

	merged := make([]any, 0, len(diskList)+len(oursList))
	emitted := make(map[string]bool, len(diskList)+len(oursList))

	for _, s := range diskList {
		if emitted[s] {
			continue
		}
		if oursSet[s] || !baseSet[s] {
			merged = append(merged, s)
			emitted[s] = true
		}
	}
	for _, s := range oursList {
		if emitted[s] {
			continue
		}
		if !baseSet[s] && !diskSet[s] {
			merged = append(merged, s)
			emitted[s] = true
		}
	}
	return merged, true
}

func cloneYAMLValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = cloneYAMLValue(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = cloneYAMLValue(val)
		}
		return out
	default:
		return v
	}
}
