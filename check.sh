#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
before=976e0ac2d4fb54ec3d5ca989eb71438149bd52ad
after=91bc213f63a8f1f9539f5f113900d541d854aef6
git fetch -q origin +refs/pull/3707/head:refs/remotes/pr/3707
test "$(git rev-parse refs/remotes/pr/3707)" = "$after"
git merge-base --is-ancestor "$before" "$after"
root="$RUNNER_TEMP/generated-config-external-ignore"
mkdir -p "$root"
cat > "$root/generated_config_external_ignore_test.go" <<'GOFIXTURE'
package tsalias

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRealGitExcludesFileAndIncludeTransitions(t *testing.T) {
	const input = ".svelte-kit/tsconfig.json"
	for _, source := range []string{"core.excludesFile", "included config"} {
		t.Run(source, func(t *testing.T) {
			parent := t.TempDir()
			repo := filepath.Join(parent, "repo")
			global := filepath.Join(parent, "global.cfg")
			alternate := filepath.Join(parent, "other.ignore")
			included := filepath.Join(parent, "included.cfg")
			t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
			t.Setenv("GIT_CONFIG_GLOBAL", global)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(parent, "xdg"))
			require.NoError(t, os.MkdirAll(filepath.Join(repo, ".svelte-kit"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(repo, input), []byte("{}"), 0o644))
			write := func(name, text string) {
				t.Helper()
				require.NoError(t, os.WriteFile(name, []byte(text), 0o644))
			}
			git := func(args ...string) error {
				cmd := exec.Command("git", args...)
				cmd.Dir = repo
				return cmd.Run()
			}
			require.NoError(t, git("init", "--quiet"))
			write(alternate, "")
			write(global, "")
			if source == "core.excludesFile" {
				require.NoError(t, git("config", "core.excludesFile", alternate))
			} else {
				require.NoError(t, git("config", "--file", global, "include.path", included))
				write(included, "")
				write(alternate, ".svelte-kit/\n")
			}
			compare := func(phase string, want bool) {
				t.Helper()
				err := git("check-ignore", "--quiet", input)
				if want {
					require.NoError(t, err, phase)
				} else {
					var exit *exec.ExitError
					require.ErrorAs(t, err, &exit, phase)
					require.Equal(t, 1, exit.ExitCode(), phase)
				}
				got := gitIgnoredPaths(repo, []string{input})[input]
				t.Logf("%s Git=%t cached=%t", phase, want, got)
				if got != want {
					t.Errorf("%s: Git reports ignored=%t, graph admission reports %t", phase, want, got)
				}
			}
			compare("initial", false)
			if source == "core.excludesFile" {
				write(alternate, ".svelte-kit/\n")
			} else {
				require.NoError(t, git("config", "--file", included, "core.excludesFile", alternate))
			}
			compare("ignore becomes active", true)
			if source == "core.excludesFile" {
				write(alternate, "")
			} else {
				write(included, "")
			}
			compare("ignore becomes inactive", false)
		})
	}
}

func TestRealGitOnBranchIgnoreTransitions(t *testing.T) {
	const input = ".svelte-kit/tsconfig.json"
	parent := t.TempDir()
	repo := filepath.Join(parent, "repo")
	global := filepath.Join(parent, "global.cfg")
	included := filepath.Join(parent, "included.cfg")
	rules := filepath.Join(parent, "branch.ignore")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(parent, "xdg"))
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".svelte-kit"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repo, input), []byte("{}"), 0o644))
	require.NoError(t, os.WriteFile(rules, []byte(".svelte-kit/\n"), 0o644))
	git := func(args ...string) error {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		return cmd.Run()
	}
	require.NoError(t, git("init", "--quiet", "-b", "ordinary"))
	require.NoError(t, git("-c", "user.name=Validation", "-c", "user.email=validation@example.invalid", "commit", "--allow-empty", "--quiet", "-m", "original tree"))
	require.NoError(t, git("branch", "generated"))
	require.NoError(t, git("config", "--file", global, "includeIf.onbranch:generated.path", included))
	require.NoError(t, git("config", "--file", included, "core.excludesFile", rules))
	compare := func(phase string, want bool) {
		t.Helper()
		err := git("check-ignore", "--quiet", input)
		if want {
			require.NoError(t, err, phase)
		} else {
			var exit *exec.ExitError
			require.ErrorAs(t, err, &exit, phase)
			require.Equal(t, 1, exit.ExitCode(), phase)
		}
		got := gitIgnoredPaths(repo, []string{input})[input]
		t.Logf("%s Git=%t cached=%t", phase, want, got)
		if got != want {
			t.Errorf("%s: Git reports ignored=%t, graph admission reports %t", phase, want, got)
		}
	}
	compare("initial ordinary branch", false)
	require.NoError(t, git("symbolic-ref", "HEAD", "refs/heads/generated"))
	compare("same tree on generated branch", true)
	require.NoError(t, git("symbolic-ref", "HEAD", "refs/heads/ordinary"))
	compare("same tree back on ordinary branch", false)
}

GOFIXTURE
gofmt -w "$root/generated_config_external_ignore_test.go"
for label in before after; do
  case "$label" in before) pin=$before ;; after) pin=$after ;; esac
  work="$root/$label"
  git worktree add -q --detach "$work" "$pin"
  cp "$root/generated_config_external_ignore_test.go" "$work/internal/parser/tsalias/"
  cd "$work"
  set +e
  go test -trimpath ./internal/parser/tsalias -run '^TestRealGit(OnBranchIgnore|ExcludesFileAndInclude)Transitions$' -count=1 -v | sed "s/^/$label /"
  code=${PIPESTATUS[0]}
  set -e
  if [ "$label" = before ]; then test "$code" = 0; else exit "$code"; fi
done
