package contracts

import (
	"slices"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/tsitter/typescript"
)

// httpContractIDs extracts src and returns the sorted contract ids.
func httpContractIDs(h *HTTPExtractor, filePath, src string) []string {
	var ids []string
	for _, c := range h.Extract(filePath, []byte(src), nil, nil) {
		ids = append(ids, c.ID)
	}
	slices.Sort(ids)
	return ids
}

// TestJSRoutesInCommentsAreNotListed: a route in a comment is an example or was
// taken out, so only the route in code next to it counts (#2872).
func TestJSRoutesInCommentsAreNotListed(t *testing.T) {
	calls := []struct{ name, commented, code, want string }{
		{"express", "app.get('/old', old)", "app.get('/new', h)", "http::GET::/new"},
		{"fastify", "fastify.post('/old', old)", "fastify.post('/new', h)", "http::POST::/new"},
		{"koa", "router.del('/old', old)", "router.del('/new', h)", "http::DELETE::/new"},
		{"nestjs", "@Get('/old')", "class A { @Get('/new') a() {} }", "http::GET::/new"},
		{"route object", "fastify.route({ method: 'GET', url: '/old' })", "fastify.route({ method: 'GET', url: '/new' })", "http::GET::/new"},
		{"route chain", "app.route('/old').get(old)", "app.route('/new').get(h)", "http::GET::/new"},
		{"fetch", "fetch('/api/old')", "fetch('/api/new')", "http::GET::/api/new"},
		{"client alias", "apiGet('/api/old')", "apiGet('/api/new')", "http::GET::/api/new"},
	}
	places := []struct{ name, src string }{
		{"line comment", "// OLD\nNEW\n"},
		{"no space", "//OLD\nNEW\n"},
		{"after code", "NEW // OLD\n"},
		{"block comment", "/* OLD */\nNEW\n"},
		{"doc comment", "/**\n * @example\n * ```ts\n * OLD\n * ```\n */\nNEW\n"},
		{"comment ends next to the code", "/* OLD */NEW\n"},
	}
	h := &HTTPExtractor{ClientAliases: []string{"apiGet"}}
	for _, call := range calls {
		for _, place := range places {
			for _, file := range []string{"src/a.ts", "src/a.tsx", "src/a.js", "src/a.jsx"} {
				t.Run(call.name+"/"+place.name+"/"+file, func(t *testing.T) {
					src := strings.NewReplacer("OLD", call.commented, "NEW", call.code).Replace(place.src)
					if got := httpContractIDs(h, file, src); !slices.Equal(got, []string{call.want}) {
						t.Errorf("got %v, want only %s from:\n%s", got, call.want, src)
					}
				})
			}
		}
	}
}

// TestJSRoutesAfterCommentMarkersInOtherText: `//` and `/*` also occur in
// strings, templates, regular expressions and JSX text, where they start no
// comment.
func TestJSRoutesAfterCommentMarkersInOtherText(t *testing.T) {
	for name, src := range map[string]string{
		"url in a string":       "const u = 'https://example.com'; app.get('/new', h)\n",
		"glob in a string":      "const g = 'src/**'; const e = '/*'\napp.get('/new', h)\n",
		"url in a template":     "const u = `https://${host}//x`; app.get('/new', h)\n",
		"glob in a template":    "const u = `${dir}/*.ts`\napp.get('/new', h)\n",
		"regular expression":    "const r = /[/*]/; const s = /\\//; app.get('/new', h)\n",
		"quote in a comment":    "// don't\napp.get('/new', h)\n",
		"comment in a template": "const s = `${/* don't */ a}`; app.get('/new', h)\n",
		"closed comment":        "/* a */ app.get('/new', h) /* b */\n",
		"route path":            "app.get('/new', h); app.use('/*', m)\n",
	} {
		t.Run(name, func(t *testing.T) {
			for _, file := range []string{"src/a.ts", "src/a.js"} {
				if got := httpContractIDs(&HTTPExtractor{}, file, src); !slices.Equal(got, []string{"http::GET::/new"}) {
					t.Errorf("%s: got %v, want only http::GET::/new", file, got)
				}
			}
		})
	}
}

func TestReactRoutesInCommentsAreNotListed(t *testing.T) {
	src := `import { Routes, Route } from 'react-router-dom'
export const App = () => (
  <Routes>
    {/* <Route path="/old" element={<Old />} /> */}
    <Route path="/new" element={<New />} />
    <p>https://example.com</p><Route path="/next" element={<Next />} />
  </Routes>
)
`
	want := []string{"http::GET::/new", "http::GET::/next"}
	for _, file := range []string{"src/App.tsx", "src/App.jsx"} {
		if got := httpContractIDs(&HTTPExtractor{}, file, src); !slices.Equal(got, want) {
			t.Errorf("%s: got %v, want %v", file, got, want)
		}
	}
}

// TestJSRoutesUseTheTreeOfTheCaller: the tree has the route in a comment and the
// text does not, so the result shows which of them was read.
func TestJSRoutesUseTheTreeOfTheCaller(t *testing.T) {
	const src = "/**/app.get('/x', h)  \n"
	const parsed = "/*  app.get('/x', h)*/\n"
	if len(src) != len(parsed) {
		t.Fatal("the texts must have the same length")
	}
	for lang, want := range map[string][]string{
		"typescript": nil,
		"":           nil,
		"go":         {"http::GET::/x"}, // not a tree of this file, so it is parsed here
	} {
		tree, err := parser.ParseFile([]byte(parsed), typescript.GetLanguage())
		if err != nil {
			t.Fatal(err)
		}
		pt := parser.NewParseTree(tree, []byte(parsed), lang)
		var got []string
		for _, c := range (&HTTPExtractor{}).ExtractWithTree("src/a.ts", []byte(src), nil, nil, pt) {
			got = append(got, c.ID)
		}
		pt.Release()
		if !slices.Equal(got, want) {
			t.Errorf("tree of language %q: got %v, want %v", lang, got, want)
		}
	}
}

func TestJSGrammar(t *testing.T) {
	const src = "let a = <T>b; // app.get('/old', h)\n" // JSX in JavaScript, where it hides the comment
	at := strings.Index(src, "app.get")
	for _, file := range []string{"a.ts", "a.mts", "a.cts", "a.MTS"} {
		if !newJSSyntax(file, "typescript", src, nil).inComment(at) {
			t.Errorf("%s: the comment was not found", file)
		}
	}
	if newJSSyntax("a.js", "javascript", src, nil).inComment(at) {
		t.Error("a.js: the text no longer tells the grammars apart")
	}
}

// TestJSCommentPossibleAt compares the lookup with a plain scan at every offset.
func TestJSCommentPossibleAt(t *testing.T) {
	scan := func(text string, offset int) bool {
		before := text[:offset]
		if strings.Contains(before[strings.LastIndexByte(before, '\n')+1:], "//") {
			return true
		}
		opened := strings.LastIndex(before, "/*")
		return opened >= 0 && !strings.Contains(before[opened+2:], "*/")
	}
	const src = "/* a */ b // c\nd"
	if s := newJSSyntax("a.ts", "typescript", src, nil); s.commentPossibleAt(8) || s.commentPossibleAt(len(src)-1) {
		t.Error("no comment is possible after its end")
	}
	for _, src := range []string{
		"", "/", "//", "/*", "*/", "/*/", "/**/", "/*/*/", "//*", "a // b\nc /* d\ne */ f // g\n",
		"/* a */ b */ c /* d", "x\n//\n/**\n * //\n */\ny", "'/*' '*/' // /* \n z */ y",
	} {
		s := newJSSyntax("a.ts", "typescript", src, nil)
		for offset := range len(src) + 1 {
			// A marker that starts before offset and ends after it counts here,
			// which can only make the answer "possible".
			if scan(src, offset) && !s.commentPossibleAt(offset) {
				t.Errorf("%q at %d: a comment is possible", src, offset)
			}
		}
	}
}

// TestJSInlineHandlers: the last argument decides, and names used inside a
// function are no handlers (#2872).
func TestJSInlineHandlers(t *testing.T) {
	const file = "src/a.ts"
	const inline = file + "::express-handler@1"
	nodes := makeNodes(file, []struct {
		name       string
		start, end int
	}{{"save", 5, 5}, {"list", 6, 6}, {"wrap", 7, 7}, {"c", 8, 8}})
	own := &graph.Node{ID: inline, Name: "route handler", Kind: graph.KindFunction, FilePath: file, StartLine: 1, EndLine: 1}

	for args, want := range map[string]string{
		"async (c) => save(c)":                         inline,
		"c => save(c)":                                 inline,
		"async c => { return save(c) }":                inline,
		"async function (c) { return save(c) }":        inline,
		"function* (c) { yield save(c) }":              inline,
		"wrap, async (c) => save(c)":                   inline,
		"wrap(async (c) => save(c))":                   inline,
		"wrap(async (c) => save(c), { role: 'x' })":    inline,
		"wrap(wrap((c) => save(c)))":                   inline,
		"async (c) => save(c), { onError: list }":      inline,
		"save as Handler":                              file + "::save",
		"list":                                         file + "::list",
		"auth(list)":                                   file + "::list",
		"auth(save, list)":                             file + "::list",
		"async (c, next) => next(), list":              file + "::list",
		"auth(list, 'a => b', /function/, `() => {}`)": file + "::list",
	} {
		t.Run(args, func(t *testing.T) {
			got := (&HTTPExtractor{}).Extract(file, []byte("app.get('/x', "+args+")\n"), append(slices.Clone(nodes), own), nil)
			if len(got) != 1 || got[0].SymbolID != want {
				t.Errorf("got %+v, want one route that belongs to %s", got, want)
			}
		})
	}
}

// TestJSInlineHandlerWithoutItsNode: the parser makes no node for a path that is
// no plain string. The route then belongs to no function rather than to one that
// its handler mentions.
func TestJSInlineHandlerWithoutItsNode(t *testing.T) {
	const file = "src/a.ts"
	nodes := makeNodes(file, []struct {
		name       string
		start, end int
	}{{"save", 5, 5}})
	got := (&HTTPExtractor{}).Extract(file, []byte("app.get(`/x`, async (c) => save(c))\n"), nodes, nil)
	if len(got) != 1 || got[0].SymbolID != "" {
		t.Errorf("got %+v, want one route without a function", got)
	}
}
