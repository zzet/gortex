package mcp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/zzet/gortex/internal/workspace"
)

// skillDelivery decides where generate_skill puts a skill when the caller
// names no output_dir, and what the result tells the caller about it. It is
// the one branch point between "write the skill where Claude Code loads it"
// and any other way of handing a skill over — staging it for the user today,
// delivering it over MCP to a client that supports that later.
type skillDelivery interface {
	// defaultOutputDir is the directory SKILL.md and references/ are
	// written to when output_dir is empty.
	defaultOutputDir(repoRoot, skillName string) string
	// prepare runs once before the first file is written to outputDir.
	prepare(ctx context.Context, s *Server, repoRoot, outputDir string) error
	// annotate adds the delivery's own fields to the tool result.
	annotate(result map[string]any, repoRoot, skillName, outputDir string, dryRun bool)
}

// skillDeliveryFor picks the delivery for this request. Agent sessions may
// not write .claude/skills (it is agent configuration: a skill instructs every
// later agent in the repository), so their skills are staged for the user to
// review and install. The operator channel installs directly, as before.
func (s *Server) skillDeliveryFor(ctx context.Context) skillDelivery {
	if s.confineCallerPaths(ctx) {
		return stagedSkillDelivery{}
	}
	return installedSkillDelivery{}
}

// installedSkillDelivery writes the skill where Claude Code loads it.
type installedSkillDelivery struct{}

func (installedSkillDelivery) defaultOutputDir(repoRoot, skillName string) string {
	return installedSkillDir(repoRoot, skillName)
}

func (installedSkillDelivery) prepare(context.Context, *Server, string, string) error { return nil }

func (installedSkillDelivery) annotate(map[string]any, string, string, string, bool) {}

// stagedSkillsDir is where agent-session skills are staged, under Gortex's
// per-repository state directory. That directory is excluded from indexing
// and git-ignored, and the agent-config refusal does not cover it.
var stagedSkillsDir = filepath.Join(workspace.IndexDir, "generated-skills")

// stagedSkillDelivery stages the skill under .gortex/generated-skills/<name>/
// and tells the caller the user must review it and move it into
// .claude/skills/<name>/ to activate it.
type stagedSkillDelivery struct{}

func (stagedSkillDelivery) defaultOutputDir(repoRoot, skillName string) string {
	return filepath.Join(repoRoot, stagedSkillsDir, skillName)
}

// prepare readies the staging directory. Every directory on the way —
// .gortex, generated-skills and the skill's own — must be a real directory
// (or not exist yet): a link there would carry the staged files, or the
// git-ignore file, into whatever it points at, even another directory in the
// repository that the ignore file would then hide from git. A skill staged
// before is removed first, so a re-run leaves no stale references. The state
// directory's git-ignore file is written, through the guarded output writer,
// only when there is none.
func (stagedSkillDelivery) prepare(ctx context.Context, s *Server, repoRoot, outputDir string) error {
	stateDir := filepath.Join(repoRoot, workspace.IndexDir)
	for _, dir := range []string{stateDir, filepath.Dir(outputDir), outputDir} {
		fi, err := os.Lstat(dir)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("inspect %s: %w", dir, err)
		}
		if !fi.IsDir() {
			return fmt.Errorf("cannot stage the skill: %s is not a plain directory (a link or a file); remove it and retry", dir)
		}
	}
	if err := os.RemoveAll(outputDir); err != nil {
		return fmt.Errorf("clear the previously staged skill %s: %w", outputDir, err)
	}
	gitignore := filepath.Join(stateDir, ".gitignore")
	fi, err := os.Lstat(gitignore)
	switch {
	case os.IsNotExist(err):
		return s.writeOutputFile(ctx, gitignore, []byte(workspace.DefaultIndexGitignore))
	case err != nil:
		return fmt.Errorf("inspect %s: %w", gitignore, err)
	case !fi.Mode().IsRegular():
		return fmt.Errorf("cannot stage the skill: %s is not a regular file (a link?); remove it and retry", gitignore)
	}
	return nil
}

func (stagedSkillDelivery) annotate(result map[string]any, repoRoot, skillName, outputDir string, dryRun bool) {
	activate := installedSkillDir(repoRoot, skillName)
	move := skillMoveCommand(outputDir, activate)
	verb := "was staged"
	if dryRun {
		verb = "would be staged"
	}
	result["staged"] = true
	result["activate_dir"] = activate
	result["move_command"] = move
	result["next_step"] = fmt.Sprintf(
		"The skill %s at %s and is NOT active. Agent sessions cannot write .claude/skills, so ask the user to review it and move it to %s to activate it (if that directory already exists, remove or merge it first): %s",
		verb, outputDir, activate, move)
}

// installedSkillDir is where Claude Code loads a project skill from.
func installedSkillDir(repoRoot, skillName string) string {
	return filepath.Join(repoRoot, ".claude", "skills", skillName)
}

// skillMoveCommand is the shell command that installs a staged skill: POSIX sh
// everywhere but Windows, PowerShell there.
func skillMoveCommand(from, to string) string {
	if runtime.GOOS == "windows" {
		q := func(p string) string { return "'" + strings.ReplaceAll(p, "'", "''") + "'" }
		return fmt.Sprintf("New-Item -ItemType Directory -Force -Path %s | Out-Null; Move-Item -Path %s -Destination %s",
			q(filepath.Dir(to)), q(from), q(to))
	}
	q := func(p string) string { return "'" + strings.ReplaceAll(p, "'", `'\''`) + "'" }
	return fmt.Sprintf("mkdir -p %s && mv %s %s", q(filepath.Dir(to)), q(from), q(to))
}
