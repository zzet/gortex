package ohmypi

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/internalutil"
	"github.com/zzet/gortex/internal/agents/skillpack"
	"github.com/zzet/gortex/internal/profiles"
)

const (
	skillsDirName = "skills"
	skillFileName = "SKILL.md"
)

// CuratedSkillNames returns the curated pack's skill IDs sorted for
// deterministic planning and rendering.
func CuratedSkillNames() []string {
	names := make([]string, 0, len(agents.GlobalSkills))
	for name := range agents.GlobalSkills {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// CuratedSkills renders agents.GlobalSkills into OMP's SKILL.md envelope
// (`name` + `description` frontmatter, matching OMP 19+'s
// `requireDescription: true` native skill loader), keyed by skill ID.
func CuratedSkills() map[string]string {
	out := make(map[string]string, len(agents.GlobalSkills))
	for id, sharedBody := range agents.GlobalSkills {
		skill, err := skillpack.Parse(id, sharedBody)
		if err != nil {
			continue
		}
		out[id] = skillpack.RenderFrontmatter([][2]string{
			{"name", skill.ID},
			{"description", skill.Description},
		}) + skill.Body
	}
	return out
}

// CuratedSkillsRoot resolves `<agentDir>/skills`, where OMP 19+'s native
// skill loader discovers user-level skills (`SKILL.md`).
func CuratedSkillsRoot(home string) string {
	dir := AgentDir(home)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, skillsDirName)
}

func curatedSkillPath(home, id string) string {
	root := CuratedSkillsRoot(home)
	if root == "" {
		return ""
	}
	return filepath.Join(root, id, skillFileName)
}

func curatedSkillSpec(root string) skillpack.SyncSpec {
	if root == "" {
		return skillpack.SyncSpec{}
	}
	rendered := CuratedSkills()
	return skillpack.SyncSpec{
		Dir:         root,
		FileName:    skillFileName,
		Rendered:    rendered,
		KnownHashes: skillpack.AddWorktreeV1Hashes(rendered, profiles.WorktreeBranchRoutingPolicy, skillpack.PreWorktreeClaudeSkillHashes()),
	}
}

func installCuratedSkills(env agents.Env, opts agents.ApplyOpts) []agents.FileAction {
	out, err := skillpack.Sync(env.Stderr, curatedSkillSpec(CuratedSkillsRoot(env.Home)), nil, opts)
	if err != nil {
		internalutil.Warnf(env.Stderr, "oh-my-pi skills: %v", err)
	}
	return out
}

// SyncSkills reshapes an already-installed `<agentDir>/skills` tree to the
// allowed subset (nil = every shipped skill). Driven by `gortex instructions switch`.
// No-ops when the skills directory has not been installed on this machine.
func SyncSkills(w io.Writer, home string, allowed []string, opts agents.ApplyOpts) ([]agents.FileAction, error) {
	root := CuratedSkillsRoot(home)
	if root == "" {
		return nil, nil
	}
	if _, err := os.Stat(root); err != nil {
		return nil, nil
	}
	return skillpack.Sync(w, curatedSkillSpec(root), allowed, opts)
}

// OwnedFiles makes the user-level curated skills part of the post-upgrade refresh.
func (a *Adapter) OwnedFiles(env agents.Env) []agents.OwnedFile {
	if env.Home == "" {
		return nil
	}
	return skillpack.OwnedFiles(curatedSkillSpec(CuratedSkillsRoot(env.Home)))
}

func isShippedSkill(path, id string, spec skillpack.SyncSpec) bool {
	if !isRegularFile(path) {
		return false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	shipped, ok := spec.Rendered[id]
	if ok && string(data) == shipped {
		return true
	}
	if hashes := spec.KnownHashes[id]; len(hashes) > 0 {
		sum := sha256.Sum256(data)
		return slices.Contains(hashes, hex.EncodeToString(sum[:]))
	}
	return false
}

func removeOwnedSkills(env agents.Env, opts agents.ApplyOpts) (int, []string) {
	spec := curatedSkillSpec(CuratedSkillsRoot(env.Home))
	removed := 0
	var failures []string

	for _, id := range CuratedSkillNames() {
		path := curatedSkillPath(env.Home, id)
		if !isShippedSkill(path, id, spec) {
			continue
		}
		if opts.DryRun {
			removed++
			continue
		}
		if err := os.Remove(path); err != nil {
			failures = append(failures, fmt.Sprintf("oh-my-pi skill %s: %v", path, err))
			continue
		}
		removed++
		internalutil.Logf(env.Stderr, "[gortex uninstall] removed %s", path)
		_ = os.Remove(filepath.Dir(path)) // prune if empty
	}

	if removed > 0 && !opts.DryRun {
		_ = os.Remove(CuratedSkillsRoot(env.Home)) // prune if empty
	}
	return removed, failures
}
