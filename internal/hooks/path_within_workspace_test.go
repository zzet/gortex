package hooks

import "testing"

func TestPathWithinWorkspaceExpandsHome(t *testing.T) {
	home := fixtureAbs("/home/agent")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	repo := fixtureAbs("/home/agent/repo")

	cases := []struct {
		scope string
		want  bool
	}{
		{"internal", true},
		{"~/repo/internal", true},
		{"~/other", false},
		{"~", false},
		{"~someone/repo", false},
	}
	for _, tc := range cases {
		if got := pathWithinWorkspace(repo, tc.scope); got != tc.want {
			t.Errorf("pathWithinWorkspace(%q) = %v, want %v", tc.scope, got, tc.want)
		}
	}
}

func TestBashSearchTargetsWorkspaceScopes(t *testing.T) {
	home := fixtureAbs("/home/agent")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	repo := fixtureAbs("/home/agent/repo")

	cases := []struct {
		command string
		want    bool
	}{
		{"rg -j 8 foo ~/other", false},
		{"rg --max-depth 2 foo internal", true},
		{"grep -rne foo ~/other", false},
		{"grep -rne foo internal", true},
	}
	for _, tc := range cases {
		if got := bashSearchTargetsWorkspace(tc.command, repo, BashActionGrepLike); got != tc.want {
			t.Errorf("bashSearchTargetsWorkspace(%q) = %v, want %v", tc.command, got, tc.want)
		}
	}
}
