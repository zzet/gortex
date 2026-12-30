package languages

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	dgrammar "github.com/gdamore/tree-sitter-d/bindings/go"
	gleam "github.com/gleam-lang/tree-sitter-gleam/bindings/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// The capture names the forest walker reads or deliberately passes over. A name
// outside this list needs a decision in forest/tags.go before it is added here.
var knownTagCaptures = []string{
	"name", "ignore",
	"definition.function", "definition.macro", "definition.method", "definition.class", "definition.struct",
	"definition.union", "definition.enum", "definition.type", "definition.interface", "definition.trait",
	"definition.constant", "definition.variable", "definition.field", "definition.module", "definition.namespace",
	"definition.parameter", "definition.constructor",
	"reference.call", "reference.function", "reference.implementation", "reference.type", "reference.class",
	"reference.module", "reference.constructor",
}

var tagCommentsAndStrings = regexp.MustCompile(`"(\\.|[^"\\])*"|;[^\n]*`)

// Some grammar modules do not expose their tags query, so Gortex carries a copy.
// A module update must not leave the copy behind or bring a capture nobody reads.
func TestTagsQueryCopies(t *testing.T) {
	for _, c := range []struct {
		module string
		copied []byte
		lang   *sitter.Language
	}{
		{"github.com/gdamore/tree-sitter-d", dTagsQuery, sitter.NewLanguage(dgrammar.Language())},
		{"github.com/gleam-lang/tree-sitter-gleam", gleamTagsQuery, sitter.NewLanguage(gleam.Language())},
	} {
		t.Run(c.module, func(t *testing.T) {
			out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", c.module).Output()
			require.NoError(t, err)
			upstream, err := os.ReadFile(filepath.Join(strings.TrimSpace(string(out)), "queries", "tags.scm"))
			require.NoError(t, err)

			lf := func(b []byte) string { return strings.ReplaceAll(string(b), "\r\n", "\n") }
			header, body, found := strings.Cut(lf(c.copied), "\n\n")
			require.True(t, found, "the copy starts with a header and an empty line: %q", header)
			assert.Equal(t, lf(upstream), body, "the module's queries/tags.scm changed: refresh the copy and its header")

			// The forest walker drops a query that does not compile without a word.
			_, err = parser.NewPreparedQuery(string(c.copied), c.lang)
			require.NoError(t, err)

			for _, m := range regexp.MustCompile(`@([A-Za-z0-9_.-]+)`).FindAllStringSubmatch(tagCommentsAndStrings.ReplaceAllString(lf(upstream), ""), -1) {
				assert.True(t, slices.Contains(knownTagCaptures, m[1]), "capture @%s is not read by forest/tags.go", m[1])
			}
		})
	}
}
