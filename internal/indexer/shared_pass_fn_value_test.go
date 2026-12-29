//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"maps"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// Saves of different files that share one derived pass leave the links a new
// index has: no use of a field leads to a method of the same name, and no
// function used as a value loses its link.
func TestSavesSharingAPassKeepFnValueLinks(t *testing.T) {
	const (
		status  = "package report\n\nimport (\n\t\"net/http\"\n\n\t\"example.com/p/shapes\"\n)\n\nvar shape shapes.Shape\n\nfunc status(res *http.Response) int {\n\tcode := res.StatusCode\n\treturn code\n}\n"
		renamed = "package report\n\nimport (\n\t\"net/http\"\n\n\t\"example.com/p/shapes\"\n)\n\nvar shape shapes.Shape\n\nfunc codeOf(res *http.Response) int {\n\tcode := res.StatusCode\n\treturn code\n}\n"
		user    = "package report\n\nimport \"example.com/p/shapes\"\n\nfunc pick() any {\n\tfn := shapes.Shared\n\treturn fn\n}\n"
		other   = "package report\n\nfunc other() int { return 1 }\n"
		changed = "package report\n\nfunc other() int { return 2 }\n\nfunc another() {}\n"
		method  = "package shapes\n\ntype Shape struct{}\n\nfunc (s *Shape) StatusCode() int { return 1 }\n"
		shared  = "package shapes\n\nfunc Shared() {}\n"
		typed   = "package shapes\n\nfunc Shared(n int) {}\n"
		gone    = "package shapes\n\nfunc Unrelated() {}\n"
		comment = "\n// saved\n"

		statusFile = "report/status.go"
		userFile   = "report/user.go"
		otherFile  = "report/other.go"
		sharedFile = "shapes/shared.go"
	)
	type save struct{ file, content string }
	for _, tc := range []struct {
		name  string
		saves []save
	}{
		{"use_then_other", []save{{statusFile, "// moved\n" + status}, {otherFile, changed}}},
		{"other_then_use", []save{{otherFile, changed}, {statusFile, "// moved\n" + status}}},
		{"use_then_comment", []save{{statusFile, "// moved\n" + status}, {otherFile, other + comment}}},
		{"comment_then_use", []save{{otherFile, other + comment}, {statusFile, "// moved\n" + status}}},
		{"use_comment_then_other", []save{{statusFile, status + comment}, {otherFile, changed}}},
		{"other_then_use_comment", []save{{otherFile, changed}, {statusFile, status + comment}}},
		{"use_renamed_then_other", []save{{statusFile, renamed}, {otherFile, changed}}},
		{"other_between_use_and_rename", []save{{statusFile, "// moved\n" + status}, {otherFile, changed}, {statusFile, renamed}}},
		{"signature_then_user", []save{{sharedFile, typed}, {userFile, "// moved\n" + user}}},
		{"signature_then_user_twice", []save{{sharedFile, typed}, {userFile, "// moved\n" + user}, {userFile, "// moved\n\n" + user}}},
		{"function_gone_and_back", []save{{sharedFile, gone}, {userFile, "// moved\n" + user}, {sharedFile, shared}}},
		{"function_back_before_user", []save{{sharedFile, gone}, {sharedFile, shared}, {userFile, "// moved\n" + user}}},
		{"function_gone", []save{{sharedFile, gone}, {userFile, "// moved\n" + user}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{
				"go.mod":          "module example.com/p\n\ngo 1.22\n",
				"shapes/shape.go": method,
				sharedFile:        shared,
				statusFile:        status,
				userFile:          user,
				otherFile:         other,
			}
			f := newCatchupCarryFixture(t, maps.Clone(files))
			typeCheckStatusCode(t, f.store)
			require.Contains(t, strings.Join(catchupEdges(f.store), "\n"), "repo/report/user.go::pick -references-> repo/shapes/shared.go::Shared @")
			for _, s := range tc.saves {
				files[s.file] = s.content
				f.park(t, s.file, s.content)
			}
			require.True(t, f.idx.finishParkedCatchup())

			whole := newCatchupCarryFixture(t, files).store
			typeCheckStatusCode(t, whole)
			require.Equal(t, catchupEdges(whole), catchupEdges(f.store))
			require.Equal(t, accessAndFlowEdges(whole), accessAndFlowEdges(f.store))
		})
	}
}

// typeCheckStatusCode does what the Go type check does to a use of
// http.Response.StatusCode: the link to the method the use was given by its
// name goes. There has to be one, or the test shows nothing.
func typeCheckStatusCode(t *testing.T, store *store_sqlite.Store) {
	t.Helper()
	const method = "repo/shapes/shape.go::Shape.StatusCode"
	removed := 0
	for _, edge := range store.GetInEdges(method) {
		if edge.Kind == graph.EdgeReferences && edge.FilePath == "repo/report/status.go" {
			require.True(t, store.RemoveEdge(edge.From, edge.To, edge.Kind))
			removed++
		}
	}
	require.Equal(t, 1, removed, "links by name to %s", method)
}
