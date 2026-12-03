package ohmypi

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/internalutil"
	"github.com/zzet/gortex/internal/agents/skillpack"
	"github.com/zzet/gortex/internal/profiles"
)

const (
	skillFileName  = "SKILL.md"
	commandFileExt = ".md"
)

func globalSkillsDir(home string) string {
	dir := AgentDir(home)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "skills")
}

func globalCommandsDir(home string) string {
	dir := AgentDir(home)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "commands")
}

func projectSkillsDir(root string) string {
	return filepath.Join(root, ".omp", "skills")
}

func renderSkill(s skillpack.Skill) string {
	return skillpack.RenderFrontmatter([][2]string{
		{"name", s.ID},
		{"description", s.Description},
	}) + s.Body
}

func renderCommand(c skillpack.Skill) string {
	if c.Description == "" {
		return c.Body
	}
	return skillpack.RenderFrontmatter([][2]string{
		{"description", c.Description},
	}) + "\n" + c.Body
}

// Commands parses agents.SlashCommands into host-neutral skills, borrowing
// descriptions from agents.GlobalSkills wherever both share an ID (mirroring
// internal/agents/opencode/skills.go).
func Commands() ([]skillpack.Skill, error) {
	raw := make(map[string]string, len(agents.SlashCommands))
	for file, body := range agents.SlashCommands {
		id := strings.TrimSuffix(file, commandFileExt)
		if described, ok := agents.GlobalSkills[id]; ok {
			body = described
		}
		raw[id] = body
	}
	return skillpack.ParseAll(raw)
}

func curatedSkillSpec(skillsDir string) (skillpack.SyncSpec, error) {
	skills, err := skillpack.ParseAll(agents.GlobalSkills)
	if err != nil {
		return skillpack.SyncSpec{}, fmt.Errorf("oh-my-pi curated skills: %w", err)
	}
	rendered := make(map[string]string, len(skills))
	for _, s := range skills {
		rendered[s.ID] = renderSkill(s)
	}
	return skillpack.SyncSpec{
		Dir:         skillsDir,
		FileName:    skillFileName,
		Rendered:    rendered,
		KnownHashes: skillpack.AddWorktreeV1Hashes(rendered, profiles.WorktreeBranchRoutingPolicy, nil),
	}, nil
}

func curatedSkillIDs() []string {
	skills, err := skillpack.ParseAll(agents.GlobalSkills)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(skills))
	for _, s := range skills {
		out = append(out, s.ID)
	}
	return out
}

func planSkills(env agents.Env) ([]agents.FileAction, error) {
	if env.Mode == agents.ModeGlobal {
		skillsDir := globalSkillsDir(env.Home)
		commandsDir := globalCommandsDir(env.Home)
		if skillsDir == "" {
			return nil, nil
		}
		skills, err := skillpack.ParseAll(agents.GlobalSkills)
		if err != nil {
			return nil, err
		}
		commands, err := Commands()
		if err != nil {
			return nil, err
		}
		actions := make([]agents.FileAction, 0, len(skills)+len(commands))
		for _, s := range skills {
			actions = append(actions, agents.FileAction{
				Path:   filepath.Join(skillsDir, s.ID, skillFileName),
				Action: agents.ActionWouldCreate,
			})
		}
		for _, c := range commands {
			actions = append(actions, agents.FileAction{
				Path:   filepath.Join(commandsDir, c.ID+commandFileExt),
				Action: agents.ActionWouldCreate,
			})
		}
		return actions, nil
	}
	if env.Root == "" {
		return nil, nil
	}
	actions := make([]agents.FileAction, 0, len(env.GeneratedSkills))
	dir := projectSkillsDir(env.Root)
	for _, g := range env.GeneratedSkills {
		if !skillpack.ValidID(g.DirName) {
			continue
		}
		actions = append(actions, agents.FileAction{
			Path:   filepath.Join(dir, g.DirName, skillFileName),
			Action: agents.ActionWouldCreate,
		})
	}
	return actions, nil
}

func applySkills(env agents.Env, opts agents.ApplyOpts) ([]agents.FileAction, error) {
	if env.Mode == agents.ModeGlobal {
		skillsDir := globalSkillsDir(env.Home)
		if skillsDir == "" {
			return nil, nil
		}
		spec, err := curatedSkillSpec(skillsDir)
		if err != nil {
			return nil, err
		}
		out, err := skillpack.Sync(env.Stderr, spec, nil, opts)
		if err != nil {
			return out, err
		}
		commands, err := Commands()
		if err != nil {
			return out, err
		}
		commandsDir := globalCommandsDir(env.Home)
		for _, c := range commands {
			p := filepath.Join(commandsDir, c.ID+commandFileExt)
			action, err := agents.WriteIfNotExists(env.Stderr, p, renderCommand(c), opts)
			if err != nil {
				return out, fmt.Errorf("oh-my-pi command %s: %w", c.ID, err)
			}
			out = append(out, action)
		}
		return out, nil
	}
	if env.Root == "" {
		return nil, nil
	}
	root := projectSkillsDir(env.Root)
	out := make([]agents.FileAction, 0, len(env.GeneratedSkills))
	for _, g := range env.GeneratedSkills {
		if !skillpack.ValidID(g.DirName) {
			internalutil.Warnf(env.Stderr, "oh-my-pi skill %q: skipped invalid directory name", g.DirName)
			continue
		}
		p := filepath.Join(root, g.DirName, skillFileName)
		action, err := agents.WriteOwnedFile(env.Stderr, p, g.Content, opts)
		if err != nil {
			internalutil.Warnf(env.Stderr, "oh-my-pi skill %s: %v", g.DirName, err)
			continue
		}
		out = append(out, action)
	}
	return out, nil
}

// SyncSkills updates the curated OMP skill pack to match the active
// instruction profile (`gortex instructions switch`). No-ops when the user
// has never installed OMP skills.
func SyncSkills(w io.Writer, home string, allowed []string, opts agents.ApplyOpts) ([]agents.FileAction, error) {
	dir := globalSkillsDir(home)
	if dir == "" {
		return nil, nil
	}
	if _, err := os.Stat(dir); err != nil {
		return nil, nil
	}
	spec, err := curatedSkillSpec(dir)
	if err != nil {
		return nil, err
	}
	return skillpack.Sync(w, spec, allowed, opts)
}
