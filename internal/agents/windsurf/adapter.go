// Package windsurf implements the Gortex init integration for
// Codeium's Windsurf editor. The canonical config path is
// ~/.codeium/mcp_config.json (documented 2026-04). Earlier Windsurf
// releases used ~/.codeium/windsurf/mcp_config.json; we detect both
// and prefer the new path, leaving the old file alone so users can
// uninstall a stale install cleanly. --force takes the gortex entry
// out of the legacy file; servers the user added stay there.
//
// Docs: https://docs.windsurf.com/plugins/cascade/mcp
package windsurf

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/internalutil"
)

const Name = "windsurf"
const DocsURL = "https://docs.windsurf.com/plugins/cascade/mcp"

type Adapter struct{}

func New() *Adapter                { return &Adapter{} }
func (a *Adapter) Name() string    { return Name }
func (a *Adapter) DocsURL() string { return DocsURL }

// currentConfigPath is the path Windsurf reads today.
func currentConfigPath(home string) string {
	return filepath.Join(home, ".codeium", "mcp_config.json")
}

// legacyConfigPath is the pre-2026 path Windsurf used.
func legacyConfigPath(home string) string {
	return filepath.Join(home, ".codeium", "windsurf", "mcp_config.json")
}

// WritesCommunitiesRouting reports that this adapter merges the
// communities routing block into its instruction file (project mode).
func (a *Adapter) WritesCommunitiesRouting() bool { return true }

// CommunitiesRoutingPath reports the instruction file that carries the
// communities block in project mode.
func (a *Adapter) CommunitiesRoutingPath(env agents.Env) string {
	return filepath.Join(env.Root, ".windsurfrules")
}

func (a *Adapter) Detect(env agents.Env) (bool, error) {
	if p, err := exec.LookPath("windsurf"); err == nil && p != "" {
		return true, nil
	}
	if env.Home == "" {
		return false, nil
	}
	for _, p := range []string{
		filepath.Join(env.Home, ".codeium"),
		filepath.Join(env.Home, ".codeium", "windsurf"),
	} {
		if _, err := os.Stat(p); err == nil {
			return true, nil
		}
	}
	return false, nil
}

func (a *Adapter) Plan(env agents.Env) (*agents.Plan, error) {
	p := &agents.Plan{}
	if env.Home != "" {
		p.Files = append(p.Files, agents.FileAction{
			Path:   currentConfigPath(env.Home),
			Action: agents.ActionWouldMerge,
			Keys:   []string{"mcpServers"},
		})
	}
	if env.Mode != agents.ModeGlobal && env.SkillsRouting != "" {
		p.Files = append(p.Files, agents.FileAction{
			Path: filepath.Join(env.Root, ".windsurfrules"), Action: agents.ActionWouldMerge,
			Keys: []string{"communities-block"},
		})
	}
	return p, nil
}

func (a *Adapter) Apply(env agents.Env, opts agents.ApplyOpts) (*agents.Result, error) {
	res := &agents.Result{Name: Name, DocsURL: DocsURL}
	detected, _ := a.Detect(env)
	res.Detected = detected
	if !detected && !opts.ForceDetect {
		internalutil.Logf(env.Stderr, "[gortex init] skip Windsurf setup (Windsurf not detected)")
		return res, nil
	}
	if env.Home == "" {
		return res, fmt.Errorf("windsurf: requires a resolved home directory")
	}
	internalutil.Logf(env.Stderr, "[gortex init] setting up Windsurf integration...")

	action, err := agents.MergeJSON(env.Stderr, currentConfigPath(env.Home), func(root map[string]any, _ bool) (bool, error) {
		return agents.UpsertMCPServerChecked(root, "gortex", agents.DefaultGortexMCPEntry(), opts)
	}, opts)
	if err != nil {
		return res, err
	}
	res.Files = append(res.Files, action)

	if err := cleanLegacyWindsurfConfig(env, opts); err != nil {
		internalutil.Warnf(env.Stderr, "windsurf: legacy config left alone: %v", err)
	}

	// .windsurfrules gets a marker-guarded community-routing block
	// when skills were generated. Skipped in global mode (the file
	// is per-repo) and when --no-skills / no communities qualify.
	if env.Mode != agents.ModeGlobal && env.SkillsRouting != "" {
		rulesPath := filepath.Join(env.Root, ".windsurfrules")
		routingAction, err := agents.UpsertMarkedBlock(env.Stderr, rulesPath, env.SkillsRouting,
			agents.CommunitiesStartMarker, agents.CommunitiesEndMarker, opts)
		if err != nil {
			return res, err
		}
		res.Files = append(res.Files, routingAction)
	}

	res.Configured = true
	return res, nil
}

// cleanLegacyWindsurfConfig drops the gortex entry from the legacy
// ~/.codeium/windsurf/mcp_config.json under --force, once the current path
// has it. Everything else in the file belongs to the user and stays. When
// nothing else is left, the file is moved to a timestamped backup.
func cleanLegacyWindsurfConfig(env agents.Env, opts agents.ApplyOpts) error {
	legacy := legacyConfigPath(env.Home)
	data, err := os.ReadFile(legacy)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !opts.Force {
		internalutil.Logf(env.Stderr, "[gortex init] legacy Windsurf config %s left in place", legacy)
		return nil
	}

	// MergeJSON would read a malformed file as an empty one.
	var root map[string]any
	if err := json.Unmarshal(data, &root); err != nil {
		return fmt.Errorf("parse %s: %w", legacy, err)
	}
	agents.RemoveMCPServer(root, "gortex")
	if servers, ok := root["mcpServers"].(map[string]any); ok && len(servers) == 0 {
		delete(root, "mcpServers")
	}
	if len(root) == 0 {
		if opts.DryRun {
			internalutil.Logf(env.Stderr, "[gortex init] --force: would move legacy Windsurf config %s to a backup", legacy)
			return nil
		}
		backup := fmt.Sprintf("%s.bak-%d", legacy, time.Now().Unix())
		if err := os.Rename(legacy, backup); err != nil {
			return err
		}
		internalutil.Logf(env.Stderr, "[gortex init] --force: moved legacy Windsurf config %s to %s", legacy, backup)
		return nil
	}

	removed := false
	if _, err := agents.MergePrivateJSON(env.Stderr, legacy, func(root map[string]any, _ bool) (bool, error) {
		removed = agents.RemoveMCPServer(root, "gortex")
		return removed, nil
	}, opts); err != nil {
		return err
	}
	if opts.DryRun {
		return nil
	}
	if removed {
		internalutil.Logf(env.Stderr, "[gortex init] --force: left everything else in legacy Windsurf config %s", legacy)
	} else {
		internalutil.Logf(env.Stderr, "[gortex init] --force: legacy Windsurf config %s has no gortex entry, left unchanged", legacy)
	}
	return nil
}
