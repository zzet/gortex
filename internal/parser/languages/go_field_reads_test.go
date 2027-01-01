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

// A local hides an import of its name, from its declaration to the end of its
// scope. Before, after and outside of it the name is the package.
func TestGoFieldReadOfLocalNamedLikeAPackage(t *testing.T) {
	for body, want := range map[string][]string{
		"_ = http.Pkg == need; http := b; _ = http.Size > 0":                                {"reads Size"},
		"http := b; _ = http.Size > 0; _ = http.Name == yaml.Pkg":                           {"reads Name", "reads Size"},
		"http := &Box{}; _ = http.Size > 0":                                                 {"reads Size Box"},
		"var http *Box; _ = http.Size > 0":                                                  {"reads Size Box"},
		"var http = b; _ = http.Size > 0":                                                   {"reads Size"},
		"var (\n\t\thttp = http.Pkg\n\t\tn = http.Size + 1\n\t)\n\t_ = n":                   {"reads Size"},
		"const http = 1; _ = http.Size > 0":                                                 {"reads Size"},
		"need, http := 1, b; _ = http.Size > need":                                          {"reads Size"},
		"yaml := b; _ = yaml.Size > 0":                                                      {"reads Size"},
		"http := http.Pkg; _ = http":                                                        nil,
		"{ http := b; _ = http.Size > 0 }; _ = http.Pkg == need":                            {"reads Size"},
		"if http := b; http.Size > 0 { _ = http.Name } else { _ = http.In }; x := http.Pkg": {"reads In", "reads Name", "reads Size"},
		"for http := b; http.Size > 0; http.Name++ {}; x := http.Pkg":                       {"reads Size", "writes Name"},
		"for _, http := range http.Pkg { _ = http.Size > 0 }; x := http.Pkg":                {"reads Size"},
		"switch http := b; http.Size { case http.In: }; x := http.Pkg":                      {"reads In", "reads Size"},
		"switch need { case 1: http := b; _ = http.Size > 0; case 2: _ = http.Pkg > 0 }":    {"reads Size"},
		"switch http := http.Pkg.(type) { case *Box: _ = http.Size > 0 }; x := http.Pkg":    {"reads Size"},
		"select { case http := <-ch: _ = http.Size > 0; default: _ = http.Pkg > 0 }":        {"reads Size"},
		"f := func(http *Box) bool { return http.Size > 0 }; x := http.Pkg":                 {"reads Size"},
		"f := func() (http *Box) { _ = http.Size > 0; return }; x := http.Pkg":              {"reads Size"},
		"http := b; f := func() bool { return http.Size > 0 }":                              {"reads Size"},
		"f := func() { http := b; _ = http.Size > 0 }; x := http.Pkg":                       {"reads Size"},
	} {
		t.Run(body, func(t *testing.T) { require.Equal(t, want, goFieldEdges(t, body)) })
	}
}

// A named result hides an import of its name as well.
func TestGoFieldReadOfResultNamedLikeAPackage(t *testing.T) {
	src := "package p\n\nimport \"net/http\"\n\nfunc use() (http *Box) { _ = http.Size > 0; return }\n\n" +
		"func (b *Box) own() (n int, http *Box) { _ = http.Size > 0; return }\n\nfunc pkg() bool { return http.Size > 0 }\n"
	result, err := NewGoExtractor().Extract("p.go", []byte(src))
	require.NoError(t, err)
	var from []string
	for _, e := range result.Edges {
		if e.Kind == graph.EdgeReads && e.To == "unresolved::*.Size" {
			from = append(from, e.From)
		}
	}
	require.ElementsMatch(t, []string{"p.go::use", "p.go::Box.own"}, from)
}
