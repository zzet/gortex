package ohmypi

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/internalutil"
)

// RemoveGlobal strips the user-level OMP footprint `gortex install` wrote
// (`<agentDir>/gortex.json` and `mcpServers.gortex` in `<agentDir>/mcp.json`),
// preserving customized or symlinked sidecars and sibling MCP servers.
func (a *Adapter) RemoveGlobal(env agents.Env, opts agents.ApplyOpts) (removed int, failures []string) {
	if env.Home == "" {
		return 0, []string{"oh-my-pi: global cleanup requires a resolved home directory"}
	}

	removed, failures = removeConfig(env, GlobalMCPPath(env.Home), SidecarPath(env.Home), opts)

	skillsRemoved, skillsFailures := removeOwnedSkills(env, opts)
	removed += skillsRemoved
	failures = append(failures, skillsFailures...)

	return removed, failures
}

// GlobalArtifacts returns the sorted user-level OMP paths that carry a
// Gortex-owned footprint and would be removed or cleaned by RemoveGlobal.
func GlobalArtifacts(home string) []string {
	if home == "" {
		return nil
	}
	out := configArtifacts(GlobalMCPPath(home), SidecarPath(home), agents.ModeGlobal)
	spec := curatedSkillSpec(CuratedSkillsRoot(home))
	for _, id := range CuratedSkillNames() {
		if p := spec.RemovableSkillPath(id); p != "" {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// ProjectArtifacts lists the OMP project config that uninstall can clean.
func ProjectArtifacts(root string) []string {
	if !hasProjectConfigDir(root) {
		return nil
	}
	return configArtifacts(projectMCPPath(root), ProjectSidecarPath(root), agents.ModeProject)
}

// RemoveProject cleans the Gortex-managed part of the OMP project config.
func RemoveProject(env agents.Env, opts agents.ApplyOpts) (int, []string) {
	if !hasProjectConfigDir(env.Root) {
		return 0, nil
	}
	return removeConfig(env, projectMCPPath(env.Root), ProjectSidecarPath(env.Root), opts)
}

// A project-local uninstall must never follow .omp into another directory.
func hasProjectConfigDir(root string) bool {
	if root == "" {
		return false
	}
	info, err := os.Lstat(filepath.Join(root, ".omp"))
	return err == nil && info.IsDir()
}

func configArtifacts(mcpPath, sidecarPath string, mode agents.Mode) []string {
	var paths []string
	if hasOwnedMCPServer(mcpPath, sidecarPath, mode) {
		paths = append(paths, mcpPath)
	}
	if isOwnedSidecarFile(sidecarPath, mode) {
		paths = append(paths, sidecarPath)
	}
	return paths
}

func ownsMCPServer(root map[string]any, sidecarPath string, mode agents.Mode) bool {
	servers, _ := root["mcpServers"].(map[string]any)
	entry := servers["gortex"]
	if ownsDefaultMCPEntry(entry) {
		return true
	}
	if entry == nil || mode != agents.ModeGlobal {
		return false
	}
	// A stock executable can also be emitted by absolute path when it
	// isn't on PATH. Only the exact generated stanza is owned.
	mcpEntry, _ := entry.(map[string]any)
	command, _ := mcpEntry["command"].(string)
	expected := agents.DefaultGortexMCPEntry()
	expected["command"] = command
	if isAbsoluteGortexCommand(command) && agents.MCPEntriesEqual(entry, expected) {
		return true
	}
	// A global install can pin an executable with a nonstandard basename.
	// Match that exact generated stanza against the binary in its sidecar.
	if !isRegularFile(sidecarPath) {
		return false
	}
	data, err := os.ReadFile(sidecarPath)
	if err != nil || !isOwnedSidecar(data, mode) {
		return false
	}
	var sidecar struct {
		Bin string `json:"bin"`
	}
	if json.Unmarshal(data, &sidecar) != nil || sidecar.Bin == "" {
		return false
	}
	expected["command"] = sidecar.Bin
	return agents.MCPEntriesEqual(entry, expected)
}

func isAbsoluteGortexCommand(command string) bool {
	base := filepath.Base(command)
	return filepath.IsAbs(command) && (base == defaultBin || base == defaultBin+".exe")
}

func hasOwnedMCPServer(mcpPath, sidecarPath string, mode agents.Mode) bool {
	if !isRegularFile(mcpPath) {
		return false
	}
	data, err := os.ReadFile(mcpPath)
	if err != nil {
		return false
	}
	var root map[string]any
	return json.Unmarshal(agents.StripJSONComments(data), &root) == nil && ownsMCPServer(root, sidecarPath, mode)
}

func removeConfig(env agents.Env, mcpPath, sidecarPath string, opts agents.ApplyOpts) (removed int, failures []string) {
	// Keep the sidecar until after the MCP merge, since it can establish
	// ownership of a stanza that pins a nonstandard executable name.
	if hasOwnedMCPServer(mcpPath, sidecarPath, env.Mode) {
		merge := agents.MergeJSONC
		if env.Mode == agents.ModeGlobal {
			merge = agents.MergePrivateJSONC
		}
		action, err := merge(env.Stderr, mcpPath, func(root map[string]any, _ bool) (bool, error) {
			return ownsMCPServer(root, sidecarPath, env.Mode) && agents.RemoveMCPServer(root, "gortex"), nil
		}, opts)
		if err != nil {
			return 0, []string{fmt.Sprintf("oh-my-pi: %s: %v", mcpPath, err)}
		}
		if action.Action != agents.ActionSkip {
			removed++
		}
	}
	if isOwnedSidecarFile(sidecarPath, env.Mode) {
		if !opts.DryRun {
			if err := os.Remove(sidecarPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				return removed, []string{fmt.Sprintf("oh-my-pi sidecar %s: %v", sidecarPath, err)}
			}
		}
		removed++
	} else if _, err := os.Lstat(sidecarPath); err == nil {
		internalutil.Warnf(env.Stderr, "keeping customised %s", sidecarPath)
	}
	return removed, nil
}
