package resolver

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/zzet/gortex/internal/graph"
)

func TestImbaRelativeImports(t *testing.T) {
	files := map[string]*graph.Node{}
	for _, id := range []string{"viewer/profile.imba", "viewer/lib/index.imba2", "viewer/other.ts"} {
		files[id] = &graph.Node{Kind: graph.KindFile, ID: id, FilePath: id}
	}
	const symbol = "viewer/profile.imba::validProfiles"
	files[symbol] = &graph.Node{Kind: graph.KindFunction, ID: symbol, Name: "validProfiles"}
	lookup := func(id string) *graph.Node { return files[id] }
	resolve := func(spec string) string {
		return resolveJSTSImportTarget(lookup, nil, "viewer/app.imba", spec)
	}
	assert.Equal(t, "viewer/profile.imba", resolve("./profile.js"))
	assert.Equal(t, symbol, resolve("./profile.js::validProfiles"))
	assert.Equal(t, "viewer/profile.imba", resolve("./profile.imba"))
	assert.Equal(t, "viewer/profile.imba", resolve("./profile"))
	assert.Equal(t, "viewer/lib/index.imba2", resolve("./lib"))
	assert.Equal(t, "viewer/other.ts", resolve("./other"))
	assert.Empty(t, resolve("node:fs"))
	files["viewer/profile.js"] = &graph.Node{Kind: graph.KindFile, ID: "viewer/profile.js"}
	assert.Equal(t, "viewer/profile.js", resolve("./profile.js"))
	assert.Equal(t, symbol, resolve("./profile.imba::validProfiles"))
}

func TestTypeScriptImportWithImbaSiblings(t *testing.T) {
	files := map[string]*graph.Node{}
	lookup := func(id string) *graph.Node { return files[id] }
	// Add siblings in increasing priority. An emitted .js path falls back
	// to Imba only when neither JS nor TS implementations are indexed.
	for _, ext := range []string{".imba2", ".imba", ".tsx", ".ts", ".js"} {
		id := "viewer/profile" + ext
		files[id] = &graph.Node{Kind: graph.KindFile, ID: id, FilePath: id}
		assert.Equal(t, id, resolveJSTSImportTarget(lookup, nil, "viewer/app.ts", "./profile.js"), ext)
	}
	assert.Equal(t, "viewer/profile.ts", resolveJSTSImportTarget(lookup, nil, "viewer/app.ts", "./profile"))
}
