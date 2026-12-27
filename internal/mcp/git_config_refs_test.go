package mcp

import (
	"testing"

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
