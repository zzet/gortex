package languages

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// goFieldEdges extracts body inside a function with the parameters b, c, need
// and arr, and returns its links to members as "kind name receiver".
func goFieldEdges(t *testing.T, body string) []string {
	t.Helper()
	src := "package p\n\nimport (\n\t\"net/http\"\n\t\"gopkg.in/yaml.v3\"\n)\n\n" +
		"func use(b *Box, c *Crate, need int, arr []int, ch chan int) {\n\t" + body + "\n}\n"
	result, err := NewGoExtractor().Extract("p.go", []byte(src))
	require.NoError(t, err)
	var got []string
	for _, e := range result.Edges {
		name, member := strings.CutPrefix(e.To, "unresolved::*.")
		if !member || e.Kind != graph.EdgeReads && e.Kind != graph.EdgeWrites && e.Kind != graph.EdgeCalls {
			continue
		}
		require.Equal(t, "p.go::use", e.From)
		typ, _ := e.Meta["receiver_type"].(string)
		others, _ := e.Meta[graph.MetaSameLineReceivers].(string)
		got = append(got, strings.TrimRight(fmt.Sprintf("%s %s %s %s", e.Kind, name, typ, others), " "))
	}
	slices.Sort(got)
	return got
}

// Every place that reads a field records it.
func TestGoFieldReads(t *testing.T) {
	size := []string{"reads Size Box"}
	for body, want := range map[string][]string{
		"need := b.Size; _ = need":                  size,
		"need = b.Size":                             size,
		"var need = b.Size; _ = need":               size,
		"var need int = b.Size; _ = need":           size,
		"x, y := b.Size, b.Name; _, _ = x, y":       {"reads Name Box", "reads Size Box"},
		"_ = b.Size + 1":                            size,
		"_ = need + b.Size":                         size,
		"if n := b.Size; n > 0 {}":                  size,
		"if b.Size > 0 {}":                          size,
		"for i := 0; i < b.Size; i++ {}":            size,
		"for i := range b.Size { _ = i }":           size,
		"switch b.Size {}":                          size,
		"switch need { case b.Size: }":              size,
		"_ = arr[b.Size]":                           size,
		"arr[b.Size] = 1":                           size,
		"p := &b.Size; _ = p":                       size,
		"ch <- b.Size":                              size,
		"_ = arr[b.Size:]":                          size,
		"print(b.Size)":                             size,
		"_ = Box{Size: b.Size}":                     size,
		"_ = b.Size < c.Size":                       {"reads Size Box Crate"},
		"_ = b.Size < b.Size":                       size,
		"_ = b.Size + c.Size + b.Size*c.Size":       {"reads Size Box Crate"},
		"_ = b.In.Size":                             {"reads In Box", "reads Size"},
		"b.In.Size = 1":                             {"reads In Box", "writes Size"},
		"b.Size = c.Size":                           {"reads Size Crate", "writes Size Box"},
		"b.In.Area()":                               {"calls Area", "reads In Box"},
		"b.List[0] = 1":                             {"reads List Box"},
		"_ = func() int { return 1 + b.Size }":      size,
		"_ = yamlLike(b).Size":                      {"reads Size"},
		"for b.Size = range arr { _ = c.Size }":     {"reads Size Crate"},
		"select { case b.Size = <-ch: _ = c.Name }": {"reads Name Crate"},
	} {
		t.Run(body, func(t *testing.T) { require.Equal(t, want, goFieldEdges(t, body)) })
	}
}

// Calls, assignment targets, packages and types are no reads of a field.
func TestGoFieldReadsLeaveOtherSelectorsAlone(t *testing.T) {
	for body, want := range map[string][]string{
		"b.Area()":                           {"calls Area Box"},
		"b.Size = 1":                         {"writes Size Box"},
		"b.Size += 1":                        {"writes Size Box"},
		"b.Size++":                           {"writes Size Box"},
		"b.Size--":                           {"writes Size Box"},
		"b.Size, c.Size = 1, 2":              {"writes Size Box"},
		"_ = need == http.StatusOK":          nil,
		"x := http.DefaultClient; _ = x":     nil,
		"_ = need == yaml.ScalarNode":        nil,
		"var r http.Request; _ = r":          nil,
		"_ = []http.Header{}":                nil,
		"_ = map[string]http.Header{}":       nil,
		"_ = need > 0 && http.NoBody == nil": nil,
	} {
		t.Run(body, func(t *testing.T) { require.Equal(t, want, goFieldEdges(t, body)) })
	}
}

// A parameter hides an import of the same name.
func TestGoFieldReadOfParameterNamedLikeAPackage(t *testing.T) {
	src := "package p\n\nimport \"net/http\"\n\nfunc use(http *Box) bool { return http.Size > 0 }\n"
	result, err := NewGoExtractor().Extract("p.go", []byte(src))
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(result.Edges, func(e *graph.Edge) bool {
		return e.Kind == graph.EdgeReads && e.To == "unresolved::*.Size" && e.Meta["receiver_type"] == "Box"
	}))
}
