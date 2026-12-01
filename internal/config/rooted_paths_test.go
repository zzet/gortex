package config

import "testing"

func TestRootedOrVolume(t *testing.T) {
	cases := []struct {
		p       string
		windows bool
		want    bool
	}{
		{"/etc/evil.toml", true, true},
		{`\etc\evil.toml`, true, true},
		{`C:\x`, true, true},
		{`C:x`, true, true},
		{`c:/x`, true, true},
		{`\\server\share\x`, true, true},
		{"//server/share/x", true, true},
		{"rules/in.toml", true, false},
		{`rules\in.toml`, true, false},
		{`..\..\x`, true, false}, // escape handled by the Clean check
		{"/etc/evil.toml", false, false},
		{`C:x`, false, false},
		{"", true, false},
	}
	for _, c := range cases {
		if got := rootedOrVolume(c.p, c.windows); got != c.want {
			t.Errorf("rootedOrVolume(%q, %v) = %v, want %v", c.p, c.windows, got, c.want)
		}
	}
}

func TestRepoPathInside_RelativeEscapes(t *testing.T) {
	for p, want := range map[string]bool{
		"rules/in.toml": true,
		"a/../b.toml":   true,
		"../x.toml":     false,
		"a/../../x":     false,
		"..":            false,
		"~/x":           false,
	} {
		if got := repoPathInside(p, "/repo"); got != want {
			t.Errorf("repoPathInside(%q) = %v, want %v", p, got, want)
		}
	}
}
