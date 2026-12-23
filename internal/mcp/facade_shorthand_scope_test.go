//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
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

// An ambiguity answer leaves placeholders out of its candidates but lists
// them under their own key, so the dependency's full id is still one call
// away. An answer with no placeholder to report has no such key.
func TestShorthandAmbiguityListsHiddenPlaceholders(t *testing.T) {
	f := newShorthandScopeFixture(t)
	// A store without the per-repository finder reads every repository,
	// so the session-scope filter is what hides repo-b.
	srv := f.server(shorthandLegacyStore{f.g, &shorthandNameReads{}}, false)
	ctx := sessionCtx("s-shorthand-hint", f.repoA)

	read := func(name string) map[string]any {
		res, err := srv.handleFacade(ctx, "read", makeReq("read", map[string]any{
			"operation": "symbol", "target": map[string]any{"symbol": name}, "output": map[string]any{"format": "json"},
		}))
		require.NoError(t, err)
		require.True(t, res.IsError)
		var se StructuredError
		require.NoError(t, json.Unmarshal([]byte(extractTextFromContent(t, res.Content)), &se))
		data := se.Data
		require.Lenf(t, data["candidates"], 2, "%s", name)
		return data
	}
	// Another workspace's stub stays hidden, and get_callers, which only
	// resolves definitions, leaves out the external local.
	f.g.AddNode(&graph.Node{ID: "repo-b::stdlib::x::Twin", Name: "Twin", Kind: graph.KindFunction, RepoPrefix: "repo-b", WorkspaceID: "beta"})
	f.g.AddNode(&graph.Node{ID: "ext::go:dep::Twin#v", Name: "Twin", Kind: graph.KindLocal, FilePath: "external::go:dep"})
	require.Equal(t, []any{"ext::go:dep::Twin", "ext::go:dep::Twin#v"}, read("Twin")["placeholders"])

	res, err := srv.handleGetCallers(ctx, makeReq("get_callers", map[string]any{"id": "Twin"}))
	require.NoError(t, err)
	out := unmarshalResult(t, res)
	require.Equal(t, true, out["ambiguous"])
	require.Equal(t, []any{"ext::go:dep::Twin"}, out["placeholders"])

	// A qualified shorthand does not offer an external of its last segment.
	for _, n := range []*graph.Node{
		{ID: "repo-a/s.go::Server.Close", Name: "Close", Kind: graph.KindMethod, RepoPrefix: "repo-a", WorkspaceID: "alpha", FilePath: "repo-a/s.go"},
		{ID: "repo-a/t.go::Server.Close", Name: "Close", Kind: graph.KindMethod, RepoPrefix: "repo-a", WorkspaceID: "alpha", FilePath: "repo-a/t.go"},
		{ID: "ext::go:io::Close", Name: "Close", Kind: graph.KindFunction, FilePath: "external::go:io"},
	} {
		f.g.AddNode(n)
	}
	require.NotContains(t, read("Server.Close"), "placeholders")

	// A long list is cut to the first maxListedPlaceholders ids, with the
	// total alongside.
	for _, file := range []string{"repo-a/m1.go", "repo-a/m2.go"} {
		f.g.AddNode(&graph.Node{ID: file + "::Many", Name: "Many", Kind: graph.KindFunction, RepoPrefix: "repo-a", WorkspaceID: "alpha", FilePath: file})
	}
	for i := range maxListedPlaceholders + 5 {
		f.g.AddNode(&graph.Node{ID: fmt.Sprintf("ext::go:p%02d::Many", i), Name: "Many", Kind: graph.KindFunction, FilePath: "external::go"})
	}
	many := read("Many")
	require.Len(t, many["placeholders"], maxListedPlaceholders)
	require.Equal(t, "ext::go:p00::Many", many["placeholders"].([]any)[0])
	require.EqualValues(t, maxListedPlaceholders+5, many["placeholders_total"])
	require.NotContains(t, read("Twin"), "placeholders_total")

	f.g.AddNode(&graph.Node{ID: "repo-a/other.go::Needle", Name: "Needle", Kind: graph.KindFunction, RepoPrefix: "repo-a", WorkspaceID: "alpha", FilePath: "repo-a/other.go"})
	require.NotContains(t, read("Needle"), "placeholders")

	// Placeholders that are the candidates are not repeated.
	for _, id := range []string{"ext::go:a::Lone", "ext::go:b::Lone"} {
		f.g.AddNode(&graph.Node{ID: id, Name: "Lone", Kind: graph.KindFunction, FilePath: "external::go"})
	}
	require.NotContains(t, read("Lone"), "placeholders")
}
