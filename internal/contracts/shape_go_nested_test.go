package contracts

import (
	"testing"
)

// TestExtractGoShape_NestedAnonymousStruct guards the regression
// where the line-based extractor hoisted fields of an inline
// anonymous struct into the outer struct's field list — producing
// duplicate names when the parent and substruct shared field names
// (e.g. dashboardSnapshot's outer `Repos` / `Caveats` clashing with
// the embedded Stats.Repos / Stats.Caveats fields). React then
// rendered two children with the same key and warned in the
// dashboard.
//
// Fix: track brace depth and only emit fields at depth 0 (direct
// members of the outer struct). Nested-struct fields are dropped
// rather than mis-attributed.
func TestExtractGoShape_NestedAnonymousStruct(t *testing.T) {
	src := []byte(`type dashboardSnapshot struct {
	Stats struct {
		TotalNodes int    ` + "`json:\"total_nodes\"`" + `
		TotalEdges int    ` + "`json:\"total_edges\"`" + `
		Repos      int    ` + "`json:\"repos\"`" + `
		Caveats    int    ` + "`json:\"caveats\"`" + `
		Version    string ` + "`json:\"version\"`" + `
	} ` + "`json:\"stats\"`" + `
	Kinds     []kvEntry      ` + "`json:\"kinds\"`" + `
	Languages []kvEntry      ` + "`json:\"languages\"`" + `
	Repos     []repoEntry    ` + "`json:\"repos\"`" + `
	Activity  []changeEvent  ` + "`json:\"activity\"`" + `
	Caveats   []caveatEntry  ` + "`json:\"caveats\"`" + `
	Processes []processEntry ` + "`json:\"processes\"`" + `
}
`)
	shape := extractGoShape(src, 1, 16)
	if shape == nil {
		t.Fatal("expected non-nil shape")
	}
	seen := map[string]int{}
	for _, f := range shape.Fields {
		seen[f.Name]++
	}
	for name, count := range seen {
		if count > 1 {
			t.Errorf("field %q appears %d times — duplicate names hoist nested struct into parent", name, count)
		}
	}
	// Each top-level field must show up exactly once. We don't assert
	// the parent `stats` is present (the regex doesn't match the
	// `Stats struct {` line — that's an acceptable under-report; the
	// alternative — over-reporting with duplicates — broke the React
	// tree).
	wantTopLevel := []string{"kinds", "languages", "repos", "activity", "caveats", "processes"}
	for _, name := range wantTopLevel {
		if seen[name] != 1 {
			t.Errorf("top-level field %q expected once, got %d", name, seen[name])
		}
	}
	// Inner Stats fields MUST NOT be hoisted (they collide with the
	// outer ones). Specifically `total_nodes` is unique to the inner
	// struct, so its presence proves the bug recurred.
	if seen["total_nodes"] > 0 {
		t.Errorf("inner Stats.TotalNodes leaked into outer shape (hoisting regression)")
	}
}

// TestExtractGoShape_OneLineTypesHaveNoShape guards the fallback brace
// walk: a one-line declaration such as `type Status string` has no `{`
// in its own slice, and the walk used to run on into the next struct
// and return that struct's fields as the shape of the one-line type.
func TestExtractGoShape_OneLineTypesHaveNoShape(t *testing.T) {
	const tail = "\ntype Other struct {\n\tX int `json:\"x\"`\n}\n"
	for name, decl := range map[string]string{
		"named string": "type Status string",
		"alias":        "type A = B",
		"generic":      "type L[T any] []T",
	} {
		src := []byte("package api\n\n" + decl + "\n" + tail)
		if got := ExtractShape("api/x.go", src, 3, 3); got != nil {
			t.Errorf("%s: got shape %+v, want nil", name, got)
		}
	}

	// A struct whose end line was not recorded still yields its shape.
	src := []byte("package api\n\ntype Other struct {\n\tX int `json:\"x\"`\n}\n")
	got := ExtractShape("api/x.go", src, 3, 0)
	if got == nil || len(got.Fields) != 1 || got.Fields[0].Name != "x" {
		t.Errorf("struct with unrecorded end line: got %+v, want field x", got)
	}
}

// TestExtractGoShape_GroupedTypeBlock pins the shapes of types declared in
// one `type ( ... )` block when each is sliced by its own lines.
func TestExtractGoShape_GroupedTypeBlock(t *testing.T) {
	src := []byte("package api\n\ntype (\n\tStatus string\n\tReq struct {\n\t\tA int `json:\"a\"`\n\t}\n\tResp struct {\n\t\tB int `json:\"b\"`\n\t}\n)\n")
	if got := ExtractShape("api/x.go", src, 4, 4); got != nil {
		t.Errorf("Status: got %+v, want nil", got)
	}
	if got := ExtractShape("api/x.go", src, 8, 10); got == nil || len(got.Fields) != 1 || got.Fields[0].Name != "b" {
		t.Errorf("Resp: got %+v, want field b", got)
	}
}

// TestExtractGoShape_BraceOnNextLine reaches the forward-walk fallback: the
// declaration line opens a struct but its brace sits on the next line.
func TestExtractGoShape_BraceOnNextLine(t *testing.T) {
	src := []byte("package api\n\ntype Other struct\n{\n\tX int `json:\"x\"`\n}\n")
	got := ExtractShape("api/x.go", src, 3, 3)
	if got == nil || len(got.Fields) != 1 || got.Fields[0].Name != "x" {
		t.Errorf("got %+v, want field x", got)
	}
}
