package ohmypi

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"

	"github.com/zzet/gortex/internal/agents"
)

type ownedGlobalFile struct {
	path          string
	label         string
	pruneEmptyDir bool
}

// collectOwnedGlobalFiles returns every whole Gortex-owned user-level file under
// home (excluding mcp.json and rules/gortex.md, which are merged in place so
// user content survives). Both GlobalArtifacts and RemoveGlobal share this
// collector so preview and deletion cannot drift.
func collectOwnedGlobalFiles(home string) []ownedGlobalFile {
	if home == "" {
		return nil
	}
	var out []ownedGlobalFile

	if p := ExtensionPath(home); p != "" {
		if info, err := os.Lstat(p); err == nil && info.Mode().IsRegular() {
			if data, err := os.ReadFile(p); err == nil && isOwnedExtension(p, data) {
				out = append(out, ownedGlobalFile{path: p, label: "extension"})
			}
		}
	}
	if p := SidecarPath(home); p != "" {
		if data, err := os.ReadFile(p); err == nil && isOwnedSidecar(data) {
			out = append(out, ownedGlobalFile{path: p, label: "sidecar"})
		}
	}
	if dir := globalSkillsDir(home); dir != "" {
		if spec, err := curatedSkillSpec(dir); err == nil {
			ids := make([]string, 0, len(spec.Rendered))
			for id := range spec.Rendered {
				ids = append(ids, id)
			}
			sort.Strings(ids)
			for _, id := range ids {
				p := filepath.Join(dir, id, skillFileName)
				expected := spec.Rendered[id]
				known := spec.KnownHashes[id]
				if data, err := os.ReadFile(p); err == nil && (string(data) == expected || slices.Contains(known, agents.GeneratedHash(data))) {
					out = append(out, ownedGlobalFile{path: p, label: "skill " + id, pruneEmptyDir: true})
				}
			}
		}
	}
	if dir := globalCommandsDir(home); dir != "" {
		if commands, err := Commands(); err == nil {
			for _, c := range commands {
				p := filepath.Join(dir, c.ID+commandFileExt)
				expected := renderCommand(c)
				if data, err := os.ReadFile(p); err == nil && string(data) == expected {
					out = append(out, ownedGlobalFile{path: p, label: "command " + c.ID})
				}
			}
		}
	}
	defs := SubAgents()
	for _, id := range SubAgentNames() {
		p := subAgentPath(home, id)
		if expected, ok := defs[id]; ok && p != "" {
			if data, err := os.ReadFile(p); err == nil && string(data) == expected {
				out = append(out, ownedGlobalFile{path: p, label: "subagent " + id})
			}
		}
	}
	return out
}

// RemoveGlobal strips the user-level OMP footprint `gortex install` wrote,
// preserving any user-modified files and sibling MCP servers.
func (a *Adapter) RemoveGlobal(env agents.Env, opts agents.ApplyOpts) (removed int, failures []string) {
	if env.Home == "" {
		return 0, []string{"oh-my-pi: global cleanup requires a resolved home directory"}
	}

	for _, f := range collectOwnedGlobalFiles(env.Home) {
		if opts.DryRun {
			removed++
			continue
		}
		if err := os.Remove(f.path); err != nil {
			failures = append(failures, fmt.Sprintf("oh-my-pi %s %s: %v", f.label, f.path, err))
			continue
		}
		removed++
		if f.pruneEmptyDir {
			_ = os.Remove(filepath.Dir(f.path))
		}
	}

	ruleAction, err := removeGlobalRule(env, opts)
	if err != nil {
		failures = append(failures, fmt.Sprintf("oh-my-pi rule %s: %v", RulePath(env.Home), err))
	} else if ruleAction.Action != agents.ActionSkip {
		removed++
	}

	if mcpPath := GlobalMCPPath(env.Home); mcpPath != "" {
		if _, err := os.Stat(mcpPath); err == nil {
			action, err := agents.MergePrivateJSON(env.Stderr, mcpPath, func(root map[string]any, _ bool) (bool, error) {
				return agents.RemoveMCPServer(root, "gortex"), nil
			}, opts)
			if err != nil {
				failures = append(failures, fmt.Sprintf("oh-my-pi: %s: %v", mcpPath, err))
			} else if action.Action != agents.ActionSkip {
				removed++
			}
		}
	}

	return removed, failures
}

func removeGlobalRule(env agents.Env, opts agents.ApplyOpts) (agents.FileAction, error) {
	path := RulePath(env.Home)
	if path == "" {
		return agents.FileAction{Action: agents.ActionSkip}, nil
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return agents.FileAction{Path: path, Action: agents.ActionSkip, Reason: "missing"}, nil
	}
	if err != nil {
		return agents.FileAction{}, err
	}
	if !info.Mode().IsRegular() {
		return agents.FileAction{Path: path, Action: agents.ActionSkip, Reason: "customized"}, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return agents.FileAction{}, err
	}
	next, deleteFile, changed := stripShippedRuleBlock(string(data))
	if !changed {
		return agents.FileAction{Path: path, Action: agents.ActionSkip, Reason: "customized"}, nil
	}
	if opts.DryRun {
		if deleteFile {
			return agents.FileAction{Path: path, Action: agents.ActionWouldDelete}, nil
		}
		return agents.FileAction{Path: path, Action: agents.ActionWouldMerge}, nil
	}
	if deleteFile {
		if err := os.Remove(path); err != nil {
			return agents.FileAction{}, err
		}
		_ = os.Remove(filepath.Dir(path))
		return agents.FileAction{Path: path, Action: agents.ActionDelete}, nil
	}
	if err := agents.AtomicWriteFile(path, []byte(next), info.Mode().Perm()); err != nil {
		return agents.FileAction{}, err
	}
	return agents.FileAction{Path: path, Action: agents.ActionMerge}, nil
}

func hasRemovableGlobalRule(home string) bool {
	p := RulePath(home)
	if p == "" {
		return false
	}
	info, err := os.Lstat(p)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return false
	}
	_, _, changed := stripShippedRuleBlock(string(data))
	return changed
}

// GlobalArtifacts returns the sorted user-level OMP paths that carry a
// Gortex-owned footprint and would be removed or cleaned by RemoveGlobal.
func GlobalArtifacts(home string) []string {
	if home == "" {
		return nil
	}
	owned := collectOwnedGlobalFiles(home)
	out := make([]string, 0, len(owned)+2)
	for _, f := range owned {
		out = append(out, f.path)
	}
	if hasRemovableGlobalRule(home) {
		out = append(out, RulePath(home))
	}
	if p := GlobalMCPPath(home); p != "" && hasGlobalMCPServer(home) {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}
