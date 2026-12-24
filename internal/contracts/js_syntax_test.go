package contracts

import (
	"slices"
	"strings"
	"testing"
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
