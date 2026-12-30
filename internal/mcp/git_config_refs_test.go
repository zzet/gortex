package mcp

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestComponentsEqualFold_FoldsFullCaseLookAlikes(t *testing.T) {
	for _, tc := range []struct {
		name      string
		got       []string
		pattern   []string
		wantMatch bool
	}{
		{
			name:      "fi ligature",
			got:       []string{".cargo", "con\ufb01g.toml"},
			pattern:   []string{".cargo", "config.toml"},
			wantMatch: true,
		},
		{
			name:      "long-s wildcard component",
			got:       []string{"hooks", "x.j\u017fon"},
			pattern:   []string{"hooks", "*.json"},
			wantMatch: true,
		},
		{
			name:      "long-s code workspace",
			got:       []string{"app.code-work\u017fpace"},
			pattern:   []string{"*.code-workspace"},
			wantMatch: true,
		},
		{
			name:      "unrelated component",
			got:       []string{"con\ufb01g"},
			pattern:   []string{"check"},
			wantMatch: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.wantMatch, componentsEqualFold(tc.got, tc.pattern))
		})
	}
}

// A tracked file can be part of a repository's git config: one value over many
// lines, or a long run of spaces in it, must not cost quadratic time.
func TestParseGitConfigLongValues(t *testing.T) {
	const n = 400_000
	text := "[core]\n\tfirst = " + strings.Repeat("a\\\n", n) + "end\n\tsecond = a" + strings.Repeat(" ", n) + "b\n\thooksPath = hooks\n"
	start := time.Now()
	got := parseGitConfig(text)
	require.Less(t, time.Since(start), 5*time.Second)
	require.Equal(t, []gitConfigEntry{
		{section: "core", key: "first", value: strings.Repeat("a", n) + "end"},
		{section: "core", key: "second", value: "a" + strings.Repeat(" ", n) + "b"},
		{section: "core", key: "hookspath", value: "hooks"},
	}, got)
}
