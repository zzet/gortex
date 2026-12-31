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
