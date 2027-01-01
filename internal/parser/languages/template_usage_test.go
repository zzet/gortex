package languages

import (
	"slices"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

func TestTemplateUsage(t *testing.T) {
	const sfc = `<script setup lang="ts">
import Counter from './Counter.vue'
function noop() {}
</script>

<template>
  <div class="wrap">
    <Counter :start="0" />
    <user-card name="x" />
    <button @click="noop">plain html</button>
    <Teleport to="body"><Modal /></Teleport>
  </div>
</template>
`
	res, err := NewVueExtractor().Extract("App.vue", []byte(sfc))
	if err != nil {
		t.Fatal(err)
	}

	refs := map[string]bool{}
	for _, e := range res.Edges {
		if e.Kind == graph.EdgeReferences && strings.HasPrefix(e.To, "unresolved::") {
			refs[strings.TrimPrefix(e.To, "unresolved::")] = true
		}
	}

	// Component tags become cross-file references; kebab-case is PascalCased.
	for _, want := range []string{"Counter", "UserCard", "Modal"} {
		if !refs[want] {
			t.Errorf("missing component reference %q (got refs: %v)", want, refs)
		}
	}
	// Framework builtins and plain HTML elements are not references.
	if refs["Teleport"] {
		t.Error("framework builtin <Teleport> should be skipped")
	}
	if refs["Button"] || refs["Div"] || refs["button"] {
		t.Error("plain HTML elements should be skipped")
	}
}

// TestTemplateUsageTwoRenderSitesPositioned proves the upgrade over a
// name-deduplicated single reference: rendering the same child component at two
// template locations emits TWO positioned edges — distinct line numbers, each
// AST-resolved provenance, each carrying the template role — so find_usages can
// report every render site rather than collapsing them into one position-less
// reference.
func TestTemplateUsageTwoRenderSitesPositioned(t *testing.T) {
	const sfc = `<script setup lang="ts">
import Counter from './Counter.vue'
</script>

<template>
  <div>
    <Counter :start="0" />
    <Counter :start="1" />
  </div>
</template>
`
	res, err := NewVueExtractor().Extract("App.vue", []byte(sfc))
	if err != nil {
		t.Fatal(err)
	}

	var sites []*graph.Edge
	for _, e := range res.Edges {
		if e.Kind == graph.EdgeReferences && e.To == "unresolved::Counter" {
			sites = append(sites, e)
		}
	}
	if len(sites) != 2 {
		t.Fatalf("expected 2 positioned render edges for Counter, got %d", len(sites))
	}

	lines := map[int]bool{}
	for _, e := range sites {
		if e.Line == 0 {
			t.Errorf("render edge for Counter has no line number")
		}
		if e.Origin != graph.OriginASTResolved {
			t.Errorf("render edge at line %d origin=%v, want OriginASTResolved", e.Line, e.Origin)
		}
		if isTmpl, _ := e.Meta["template"].(bool); !isTmpl {
			t.Errorf("render edge at line %d missing Meta[template]=true", e.Line)
		}
		if got := graph.RefContextOf(e, graph.KindType); got != graph.RefContextTemplate {
			t.Errorf("render edge at line %d ref_context=%q, want %q", e.Line, got, graph.RefContextTemplate)
		}
		lines[e.Line] = true
	}
	if len(lines) != 2 {
		t.Errorf("expected 2 distinct render-site lines, got %v", lines)
	}
}

func templateExprCall(edges []*graph.Edge, from, name string) *graph.Edge {
	for _, e := range edges {
		if e.Kind != graph.EdgeCalls || e.From != from || e.To != "unresolved::"+name || e.Meta == nil {
			continue
		}
		if v, _ := e.Meta["via"].(string); v == "template_expr" {
			return e
		}
	}
	return nil
}

func TestTemplateExpr_SvelteMarkupCalls(t *testing.T) {
	src := []byte(`<script>
  function cn(x) { return x }
  function fmt(p) { return p }
</script>

<div class={cn(active)}>{fmt(price)}</div>
<ul>{items.map((i) => i)}</ul>
`)
	res, err := NewSvelteExtractor().Extract("Button.svelte", src)
	if err != nil {
		t.Fatal(err)
	}
	const comp = "Button.svelte::Button"
	if templateExprCall(res.Edges, comp, "cn") == nil {
		t.Errorf("expected a template_expr call to cn from class={cn(active)}")
	}
	if templateExprCall(res.Edges, comp, "fmt") == nil {
		t.Errorf("expected a template_expr call to fmt from {fmt(price)}")
	}
	// A method call's name is not a receiver-less free-function call.
	if templateExprCall(res.Edges, comp, "map") != nil {
		t.Errorf("method call items.map must not emit a template_expr call to map")
	}
	var sawCn bool
	for _, n := range res.Nodes {
		if n.Kind == graph.KindFunction && n.Name == "cn" {
			sawCn = true
		}
	}
	if !sawCn {
		t.Errorf("the script function cn should be present for resolution")
	}
}

func TestTemplateExpr_SvelteRuneSuppressed(t *testing.T) {
	src := []byte(`<script>
  let count = $state(0)
</script>
<button>{$state(5)}</button>
`)
	res, err := NewSvelteExtractor().Extract("Counter.svelte", src)
	if err != nil {
		t.Fatal(err)
	}
	if templateExprCall(res.Edges, "Counter.svelte::Counter", "$state") != nil {
		t.Errorf("svelte rune $state must be suppressed, not emitted as a template call")
	}
}

func TestTemplateExpr_AstroMultiLineMapBlock(t *testing.T) {
	// A helper called only inside an Astro multi-line `{collection.map(() => (...))}`
	// render block must resolve — the open-brace span is captured in one pass and
	// the frontmatter is not double-scanned.
	src := []byte(`---
function fmt(p) { return p }
const posts = []
---
<ul>
{posts.map((p) => (
  <li>{fmt(p)}</li>
))}
</ul>
`)
	res, err := NewAstroExtractor().Extract("Page.astro", src)
	if err != nil {
		t.Fatal(err)
	}
	const comp = "Page.astro::Page"
	e := templateExprCall(res.Edges, comp, "fmt")
	if e == nil {
		t.Fatalf("expected a template_expr call to fmt from the multi-line map block")
	}
	if e.Line != 7 {
		t.Errorf("fmt call line = %d (want 7, the actual call site inside the span)", e.Line)
	}
	// The `.map(` is a method call, not a free function.
	if templateExprCall(res.Edges, comp, "map") != nil {
		t.Errorf("posts.map must not emit a template_expr call to map")
	}
	// Frontmatter is delegated TS — its own `fmt` definition must not be
	// re-scanned as a markup call (only one template_expr fmt edge, from L7).
	count := 0
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeCalls && ed.To == "unresolved::fmt" && ed.Meta != nil {
			if v, _ := ed.Meta["via"].(string); v == "template_expr" {
				count++
			}
		}
	}
	if count != 1 {
		t.Errorf("expected exactly 1 template_expr fmt call (no frontmatter double-scan), got %d", count)
	}
}

func TestTemplateExpr_AstroFrontmatterCovered(t *testing.T) {
	// The Astro frontmatter is delegated TS — the markup scan must not read it:
	// a `Map<WidgetConfig>` generic must not become a `<WidgetConfig>` component
	// tag, and a frontmatter call must not be double-counted against the markup.
	src := []byte(`---
type Props = Map<WidgetConfig>;
const Title = make();
function make() { return 1 }
---
<div>{make()}</div>
<Card />
`)
	res, err := NewAstroExtractor().Extract("Page.astro", src)
	if err != nil {
		t.Fatal(err)
	}
	const comp = "Page.astro::Page"

	tagRef := func(name string) bool {
		for _, e := range res.Edges {
			if e.Kind == graph.EdgeReferences && e.From == comp && e.To == "unresolved::"+name {
				return true
			}
		}
		return false
	}
	if !tagRef("Card") {
		t.Errorf("the markup <Card /> tag should be referenced")
	}
	for _, leaked := range []string{"WidgetConfig", "Map", "Props", "Title"} {
		if tagRef(leaked) {
			t.Errorf("frontmatter identifier %s must not become a component reference", leaked)
		}
	}
	// The markup `{make()}` is the only template_expr call — the frontmatter
	// `make()` is delegated TS, not re-scanned.
	count := 0
	for _, e := range res.Edges {
		if e.Kind == graph.EdgeCalls && e.From == comp && e.To == "unresolved::make" && e.Meta != nil {
			if v, _ := e.Meta["via"].(string); v == "template_expr" {
				count++
			}
		}
	}
	if count != 1 {
		t.Errorf("expected exactly 1 template_expr make call (no frontmatter double-count), got %d", count)
	}
}

func TestTemplateMustacheSpans_MultiLine(t *testing.T) {
	// A group that opens on one line and closes several lines later is one span.
	b := []byte("a {posts.map((p) => (\n  fmt(p)\n))} b")
	spans := templateMustacheSpans(b)
	if len(spans) != 1 {
		t.Fatalf("expected 1 multi-line span, got %d", len(spans))
	}
	body := string(b[spans[0].start:spans[0].end])
	if want := "posts.map((p) => (\n  fmt(p)\n))"; body != want {
		t.Errorf("span body = %q (want %q)", body, want)
	}
}

func TestTemplateExpr_ApostropheInText(t *testing.T) {
	cases := []struct {
		name string
		ext  interface {
			Extract(string, []byte) (*parser.ExtractionResult, error)
		}
		file, comp, src string
		want            []string
	}{
		{
			name: "svelte text", ext: NewSvelteExtractor(), file: "Cart.svelte", comp: "Cart.svelte::Cart",
			src:  "<p>You don't have any items.</p>\n<b class=\"total {tone(sum)}\">{fmt(sum)}</b>\n",
			want: []string{"tone", "fmt"},
		},
		{
			name: "vue text", ext: NewVueExtractor(), file: "Cart.vue", comp: "Cart.vue::Cart",
			src:  "<template>\n<p>You don't have any items.</p>\n<b>{{ fmt(sum) }}</b>\n</template>\n",
			want: []string{"fmt"},
		},
		{
			name: "astro text", ext: NewAstroExtractor(), file: "Cart.astro", comp: "Cart.astro::Cart",
			src:  "<p>You don't have any items.</p>\n<b>{fmt(sum)}</b>\n",
			want: []string{"fmt"},
		},
		{
			name: "astro text inside a group", ext: NewAstroExtractor(), file: "Cart.astro", comp: "Cart.astro::Cart",
			src:  "{empty(cart) && <p>You don't have any items.</p>}\n<b>{fmt(sum)}</b>\n",
			want: []string{"empty", "fmt"},
		},
		{
			name: "astro leading apostrophe inside a group", ext: NewAstroExtractor(), file: "Cart.astro", comp: "Cart.astro::Cart",
			src:  "{old(cart) && (\n  <p>Music from the '90s</p>\n)}\n<b>{fmt(sum)}</b>\n",
			want: []string{"old", "fmt"},
		},
		{
			name: "astro leading apostrophe on the line of the brace", ext: NewAstroExtractor(), file: "Cart.astro", comp: "Cart.astro::Cart",
			src:  "{old(cart) && <p>Music from the '90s</p>}<b>{fmt(sum)}</b>\n",
			want: []string{"old", "fmt"},
		},
		{
			name: "astro comment", ext: NewAstroExtractor(), file: "Cart.astro", comp: "Cart.astro::Cart",
			src:  "{/* the '90s */ old(cart)}\n<b>{fmt(sum)}</b>\n",
			want: []string{"old", "fmt"},
		},
		{
			name: "svelte quote in a regex", ext: NewSvelteExtractor(), file: "Cart.svelte", comp: "Cart.svelte::Cart",
			src:  "<h2>{label(cart).replace(/\"/g, \"\")}</h2>\n<b>{fmt(sum)}</b>\n",
			want: []string{"label", "fmt"},
		},
		{
			name: "vue quote in a regex", ext: NewVueExtractor(), file: "Cart.vue", comp: "Cart.vue::Cart",
			src:  "<template>\n<h2>{{ label(cart).replace(/'/g, '') }}</h2>\n<b>{{ fmt(sum) }}</b>\n</template>\n",
			want: []string{"label", "fmt"},
		},
		{
			name: "brace in a string", ext: NewSvelteExtractor(), file: "Cart.svelte", comp: "Cart.svelte::Cart",
			src:  "<p>Don't</p>\n{wrap('}', \"it's\")}{fmt(sum)}\n",
			want: []string{"wrap", "fmt"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := tc.ext.Extract(tc.file, []byte(tc.src))
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range tc.want {
				if templateExprCall(res.Edges, tc.comp, name) == nil {
					t.Errorf("no template_expr call to %s", name)
				}
			}
		})
	}
}

// TestTemplateMustacheSpans_Script covers what can hide or fake a brace or quote
// in the script part of a group, and what is only text in nested markup. Every
// input ends with a second group, which is lost if the first one never closes.
func TestTemplateMustacheSpans_Script(t *testing.T) {
	for name, group := range map[string]string{
		"word-initial apostrophe":     `a(x) && <p>the '90s</p>`,
		"apostrophe after a child":    `a(x) && <p>the <b>real</b><br> '90s</p>`,
		"apostrophe in a fragment":    `a(x) && <>rock 'n roll<Foo /> '90s</>`,
		"string after markup":         `a(x) ? <p>the '90s</p> : '}'`,
		"string in nested expression": `a(x) && <p>'90s {f('}')} '80s</p>`,
		"returned markup":             `a(() => { return <p>the '90s</p> })`,
		"slashes in text":             `a(x) && <p>// see /* docs</p>`,
		"block comment":               `/* the '90s } */ a(x)`,
		"line comment":                "// the '90s }\n a(x)",
		"comment before markup":       "a(x) && // note\n <p>the '90s</p>",
		"HTML comment":                `a(x) && <!-- the '90s } --><p>x</p>`,
		"quote in a regex":            `a(x).replace(/"/g, "")`,
		"slashes in a regex":          `a(x).replace(/^https?:\/\//, '')`,
		"class in a regex":            `a(x).replace(/[/'}]/g, '')`,
		"attribute over two lines":    "a(x) && <p class=\"b\n c\">{f(x)}</p>",
		"backslash in an attribute":   `a(x) && <p title="C:\">y</p>`,
		"division":                    `a(x) / 2 + '}' + b / 3`,
		"comparison":                  `a <b ? '}' : c> d`,
		"block end":                   `/if`,
	} {
		t.Run(name, func(t *testing.T) {
			b := []byte("<i>{" + group + "}</i><b>{fmt(sum)}</b>")
			var got []string
			for _, s := range templateMustacheSpans(b) {
				got = append(got, string(b[s.start:s.end]))
			}
			if want := []string{group, "fmt(sum)"}; !slices.Equal(got, want) {
				t.Errorf("groups = %q, want %q", got, want)
			}
		})
	}
}
