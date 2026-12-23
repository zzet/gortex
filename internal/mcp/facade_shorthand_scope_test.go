//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// A bare-name shorthand from a bound session reads only the session's
// repositories (and the unowned bucket every scope sees) and answers exactly
// what the every-repository read answered: same canonical id, same ambiguous
// list. Unbound sessions keep the every-repository read.
func TestFacadeShorthandReadsOnlyTheSessionRepositories(t *testing.T) {
	f := newShorthandScopeFixture(t)
	cases := []struct {
		name, cwd string
		// candidates is how many definitions each name matches in scope:
		// one resolves to its id, more come back as the ambiguous list.
		candidates map[string]int
		// repos are the repositories read by name; nil means the
		// every-repository read.
		repos []string
	}{
		{"single repository", f.repoA, map[string]int{"Needle": 1, "Twin": 2, "Shared": 1, "Absent": 0}, []string{"", "repo-a"}},
		{"two-repository ceiling", f.parent, map[string]int{"Needle": 2, "Twin": 3, "Shared": 1, "Absent": 0}, []string{"", "repo-a", "repo-b"}},
		{"unbound", "", map[string]int{"Needle": 42, "Twin": 43, "Shared": 40, "Absent": 0}, nil},
	}
	for _, tc := range cases {
		for _, wrapped := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/wrapped=%v", tc.name, wrapped), func(t *testing.T) {
				ctx := context.Background()
				if tc.cwd != "" {
					ctx = sessionCtx("s-shorthand", tc.cwd)
				}
				legacy := f.server(shorthandLegacyStore{f.g, &shorthandNameReads{}}, wrapped)
				reads := &shorthandNameReads{}
				scoped := f.server(shorthandScopedStore{shorthandLegacyStore{f.g, reads}}, wrapped)
				for name, count := range tc.candidates {
					wantID, wantAmbiguous := legacy.resolveFacadeSymbolShorthand(ctx, name)
					switch count {
					case 0:
						require.Equal(t, name, wantID)
						require.Empty(t, wantAmbiguous)
					case 1:
						require.Truef(t, strings.HasSuffix(wantID, "::"+name), "%s resolves to its definition, got %q", name, wantID)
						require.Empty(t, wantAmbiguous)
					default:
						require.Equal(t, name, wantID)
						require.Lenf(t, wantAmbiguous, count, "%s", name)
					}

					reads.reset()
					gotID, gotAmbiguous := scoped.resolveFacadeSymbolShorthand(ctx, name)
					require.Equalf(t, wantID, gotID, "%s", name)
					require.Equalf(t, wantAmbiguous, gotAmbiguous, "%s", name)
					if tc.repos == nil {
						require.Equalf(t, 1, reads.storeWide, "%s: an unbound session keeps the every-repository read", name)
						require.Emptyf(t, reads.repos, "%s", name)
						continue
					}
					require.Zerof(t, reads.storeWide, "%s: a bound session read every repository's nodes of that name", name)
					require.Equalf(t, tc.repos, reads.repos, "%s", name)
				}
			})
		}
	}
}

// A placeholder (an external or a stdlib stub) answers a shorthand only
// when no indexed definition has the name (Shared in a bound session above);
// next to one it is not another candidate (Shared unbound).
func TestFacadeShorthandPrefersAnIndexedDefinitionOverPlaceholders(t *testing.T) {
	f := newShorthandScopeFixture(t)
	srv := f.server(f.g, false)
	for _, cwd := range []string{f.repoA, f.parent, ""} {
		ctx := context.Background()
		if cwd != "" {
			ctx = sessionCtx("s-shorthand-ext", cwd)
		}
		id, ambiguous := srv.resolveFacadeSymbolShorthand(ctx, "Signal")
		require.Emptyf(t, ambiguous, "cwd %q", cwd)
		require.Equalf(t, "repo-a/main.go::Signal", id, "cwd %q", cwd)
	}
}
