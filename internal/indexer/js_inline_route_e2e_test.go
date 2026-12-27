//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/zzet/gortex/internal/graph"
)

// A route with an inline handler belongs to that handler, whatever functions
// the handler mentions, in its own file or in another one. A handler given by
// name stays the function of that name (#2872).
func TestJSRouteOwnerIsTheHandlerNotWhatItMentions(t *testing.T) {
	routes := `function save(input) { return input }
function listUsers(c) { return c.json([]) }
function wrap(handler) { return handler }

app.post('/entry', async (c) => {
  return c.json(save(c.req.query()))
})
app.get('/short', c => c.text(save('x')))
app.get('/function', async function (c) { return save(c) })
app.get('/guarded', auth, async (c) => save(c))
app.get('/wrapped', wrap(async (c) => save(c), options))
app.get('/named', listUsers)
app.get('/named-wrapped', auth(listUsers))
app.get('/elsewhere', remote)
`
	g := indexFixture(t, map[string]string{
		"routes.js": routes,
		"other.js": `function c() {}
function auth(c, next) { return next() }
function options() {}
function listUsers(c) { return c.text('other') }
function remote(c) { return c.text('remote') }
`,
	})

	owners := map[string]string{}
	for _, id := range []string{
		"http::POST::/entry", "http::GET::/short", "http::GET::/function", "http::GET::/guarded",
		"http::GET::/wrapped", "http::GET::/named", "http::GET::/named-wrapped", "http::GET::/elsewhere",
	} {
		for _, e := range g.GetInEdges(id) {
			if e.Kind == graph.EdgeHandlesRoute {
				owners[strings.TrimPrefix(id, "http::")] = e.From
			}
		}
	}
	assert.Equal(t, map[string]string{
		"POST::/entry":        "routes.js::express-handler@5",
		"GET::/short":         "routes.js::express-handler@8",
		"GET::/function":      "routes.js::express-handler@9",
		"GET::/guarded":       "routes.js::express-handler@10",
		"GET::/wrapped":       "routes.js::express-handler@11",
		"GET::/named":         "routes.js::listUsers",
		"GET::/named-wrapped": "routes.js::listUsers",
		"GET::/elsewhere":     "other.js::remote",
	}, owners)
}
