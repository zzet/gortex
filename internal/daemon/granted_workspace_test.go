package daemon

import "testing"

type fakeScope struct {
	ws, prefix string
	ok         bool
}

func (f fakeScope) ScopeForCWD(string) (string, string, string, bool) {
	return f.ws, "", f.prefix, f.ok
}

// TestGrantedWorkspaceResolverRoutesOnTheGrantedName: the router follows the
// workspace the daemon granted the cwd's repo, never the raw file text, and
// falls back to local when the repo is unknown or has no explicit workspace.
func TestGrantedWorkspaceResolverRoutesOnTheGrantedName(t *testing.T) {
	if ws, ok := GrantedWorkspaceResolver(fakeScope{ws: "team", prefix: "repo", ok: true})("/r"); !ok || ws != "team" {
		t.Errorf("granted workspace must route: %q %v", ws, ok)
	}
	for name, l := range map[string]ScopeLookup{
		"unknown cwd":      fakeScope{},
		"default own name": fakeScope{ws: "repo", prefix: "repo", ok: true},
		"local sentinel":   fakeScope{ws: LocalServerSentinel, prefix: "repo", ok: true},
		"alias characters": fakeScope{ws: "a/b", prefix: "repo", ok: true},
		"nil lookup":       nil,
	} {
		if ws, ok := GrantedWorkspaceResolver(l)("/r"); ok {
			t.Errorf("%s must not route, got %q", name, ws)
		}
	}
	// A raw file claim that is not a valid name never routes either.
	if got := scanWorkspaceField([]byte("workspace: \"bad`name\"\n")); got != "" {
		t.Errorf("invalid raw workspace routed: %q", got)
	}
}
