package contracts

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestGoRoutesIgnoreSyncMapDelete(t *testing.T) {
	src := []byte(`package a

import "sync"

var global sync.Map

type store struct{ posts sync.Map }

func run(s *store, typed *sync.Map) {
	posts := &sync.Map{}
	var declared sync.Map
	posts.Delete("/a")
	declared.Delete("/b")
	typed.Delete("/c")
	global.Delete("/d")
	s.posts.Delete("/e")
}

func register(posts *Router) {
	posts.Delete("/kept", handler)
}
`)

	contracts := (&HTTPExtractor{}).Extract("a.go", src, nil, nil)

	var ids []string
	for _, c := range contracts {
		ids = append(ids, c.ID)
	}
	assert.Equal(t, []string{"http::DELETE::/kept"}, ids)
}

func TestGoRoutesKeptWithoutTypeEvidenceForReceiver(t *testing.T) {
	routes := func(src string) []string {
		var ids []string
		for _, c := range (&HTTPExtractor{}).Extract("a.go", []byte("package a\n\n"+src), nil, nil) {
			ids = append(ids, c.ID)
		}
		return ids
	}

	t.Run("same field name on an unrelated struct", func(t *testing.T) {
		assert.Equal(t, []string{"http::DELETE::/kept"}, routes(`type cache struct{ route sync.Map }

func register(s *service) { s.route.Delete("/kept", handler) }`))
	})

	t.Run("each variable has its own initializer", func(t *testing.T) {
		for _, body := range []string{
			`var records, mux = &sync.Map{}, http.NewServeMux()`,
			`records, mux := &sync.Map{}, http.NewServeMux()`,
		} {
			assert.Equal(t, []string{"http::DELETE::/kept"}, routes("func register() {\n\t"+body+`
	records.Delete("/dropped")
	mux.Delete("/kept", handler)
}`), body)
		}
		assert.Empty(t, routes(`func f() {
	var mux, records = http.NewServeMux(), &sync.Map{}
	records.Delete("/dropped")
}`))
	})

	t.Run("reviewer fixture keeps HandleFunc routes", func(t *testing.T) {
		assert.Len(t, routes(`type cache struct{ route sync.Map }

func register(s *service) {
	var records, mux = &sync.Map{}, http.NewServeMux()
	s.route.HandleFunc("/field", handler)
	mux.HandleFunc("/second", handler)
	records.Delete("/dropped")
}`), 2)
	})

	t.Run("sync.Map field is followed through the receiver type", func(t *testing.T) {
		assert.Empty(t, routes(`type cache struct{ route sync.Map }

type service struct{ cache *cache }

func (s *service) drop() { s.cache.route.Delete("/dropped") }

func f() {
	local := &cache{}
	local.route.Delete("/dropped-too")
}`))
	})

	t.Run("type switch alias shadows an outer sync.Map", func(t *testing.T) {
		assert.Equal(t, []string{"http::DELETE::/kept"}, routes(`var mux sync.Map

func f(v any) {
	switch mux := v.(type) {
	case *Router:
		mux.Delete("/kept", handler)
	}
}`))
	})
}

func TestGoRoutesDoNotResolveLocalNamesAsConstants(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "b/b.go::path", Kind: graph.KindConstant, Name: "path", FilePath: "b/b.go"})
	require.NoError(t, g.BulkSetConstantValues("", []graph.ConstantValueRow{{NodeID: "b/b.go::path", FilePath: "b/b.go", Value: "/items/1/purge"}}))

	for name, body := range map[string]string{
		"parameter":      `func f(r *Router, path string) { r.Delete(path) }`,
		"closure":        `func f(r *Router) { _ = func(path string) { r.Delete(path) } }`,
		"short variable": `func f(r *Router) { path := key(); r.Delete(path) }`,
		"range variable": `func f(r *Router) { for _, path := range keys { r.Delete(path) } }`,
		"if initializer": `func f(r *Router) { if path := key(); path != "" { r.Delete(path) } }`,
	} {
		t.Run(name, func(t *testing.T) {
			got := (&HTTPExtractor{}).ExtractWithStore("a/a.go", []byte("package a\n\n"+body), nil, nil, nil, g, "")
			assert.Empty(t, got)
		})
	}

	t.Run("package constant still resolves", func(t *testing.T) {
		got := (&HTTPExtractor{}).ExtractWithStore("a/a.go",
			[]byte("package a\n\nfunc f(r *Router) { r.Delete(path, h) }"), nil, nil, nil, g, "")
		assert.Len(t, got, 1)
	})
}

func TestWebSocketPythonEmitNeedsSocketEvidence(t *testing.T) {
	events := func(path, src string) []string {
		var ids []string
		for _, c := range (&WebSocketExtractor{}).Extract(path, []byte(src), nil, nil) {
			ids = append(ids, c.ID)
		}
		return ids
	}

	assert.Empty(t, events("replay.py", "import logging\n\nclass Replay:\n    def start(self):\n        self.emit(\"READY\")\n"))
	assert.Equal(t, []string{"ws::joined"}, events("app.py", "from flask_socketio import SocketIO\n\nbus.emit(\"joined\")\n"))
	assert.Equal(t, []string{"ws::joined"}, events("app.py", "from .extensions import sio\n\nbus.emit(\"joined\")\n"))
	assert.Equal(t, []string{"ws::joined"}, events("handlers.py", "def f(socketio):\n    socketio.emit(\"joined\")\n"))
	assert.Equal(t, []string{"ws::joined"}, events("client.ts", "bus.emit(\"joined\")\n"))
}
