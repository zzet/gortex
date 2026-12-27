//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// A call by name only can be guessed to be the function that another call of the
// same line names. Both links are one row then. The guess gets taken back, and
// the other call keeps its link and its place as an argument: in a new index,
// after a start and after a save.
func TestTakingAGuessBackKeepsTheOtherCallOfTheLine(t *testing.T) {
	const (
		field = "package fields\n\ntype Field struct{}\n\nfunc Bool(key string, yes bool) Field { return Field{} }\n"
		use   = `package sub

import (
	"log/slog"

	"example.org/fields"
)

func Outer(attr slog.Attr) fields.Field {
	return fields.Bool(attr.Key, attr.Value.Bool())
}

func Second(attr slog.Attr) bool {
	return both(attr.Value.Bool(), fields.Bool(attr.Key, true))
}

func Alone(attr slog.Attr) bool {
	return attr.Value.Bool()
}

func Passed(attr slog.Attr) {
	take(fields.Bool(attr.Key, attr.Value.Bool()))
}

func take(field fields.Field) {}

func both(yes bool, field fields.Field) bool { return yes }
`
		other = "package other\n\ntype Bool bool\n"
		more  = "\nfunc more() {}\n"
	)
	files := map[string]string{
		"app/go.mod":   "module example.org/fields\n\ngo 1.24\n",
		"app/field.go": field, "app/sub/use.go": use, "app/other/other.go": other,
	}
	save := func(w *startWorkspace, name, content string) {
		path := filepath.Join(w.repos[0].Path, filepath.FromSlash(name))
		bumpMtime(t, path, content)
		_, err := w.mi.IncrementalReindexRepo("app", []string{path})
		require.NoError(t, err)
	}
	calls := func(w *startWorkspace) []string {
		return slices.DeleteFunc(w.links(), func(link string) bool {
			return !strings.Contains(link, " -calls-> ") && !strings.Contains(link, "::take#param:field ")
		})
	}
	for name, tc := range map[string]struct {
		edited string
		again  func(w *startWorkspace, content string)
	}{
		"upgrade":              {"", func(w *startWorkspace, _ string) { w.upgrade() }},
		"start":                {"app/sub/use.go", func(w *startWorkspace, content string) { w.restart("app/sub/use.go", content, nil) }},
		"save of the calls":    {"app/sub/use.go", func(w *startWorkspace, content string) { save(w, "sub/use.go", content) }},
		"save of the function": {"app/field.go", func(w *startWorkspace, content string) { save(w, "field.go", content) }},
		"save of the name":     {"app/other/other.go", func(w *startWorkspace, content string) { save(w, "other/other.go", content) }},
	} {
		t.Run(name, func(t *testing.T) {
			changed := maps.Clone(files)
			if tc.edited != "" {
				changed[tc.edited] += more
			}
			fresh := calls(newStartWorkspace(t, changed))
			requireCall := func(want string) {
				require.True(t, slices.Contains(fresh, want), "no %q in:\n%s", want, strings.Join(fresh, "\n"))
			}
			requireCall("app/sub/use.go::Outer -calls-> app/field.go::Bool @app/sub/use.go:10")
			requireCall("app/sub/use.go::Second -calls-> app/field.go::Bool @app/sub/use.go:14")
			requireCall("app/sub/use.go::Alone -calls-> unresolved::*.Bool @app/sub/use.go:18")
			requireCall("app/sub/use.go::Passed -calls-> app/field.go::Bool @app/sub/use.go:22")
			require.Contains(t, strings.Join(fresh, "\n"), " -arg_of-> app/sub/use.go::take#param:field @app/sub/use.go:22")
			w := newStartWorkspace(t, files)
			tc.again(w, changed[tc.edited])
			require.Equal(t, fresh, calls(w))
		})
	}
}
